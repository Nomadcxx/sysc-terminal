package wayland

import (
	"context"
	"errors"
	"fmt"
	"image"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Nomadcxx/sysc-terminal/internal/effect"
	"github.com/Nomadcxx/sysc-terminal/internal/raster"
	"github.com/Nomadcxx/sysc-terminal/internal/wayland/fractionalscale"
	"github.com/Nomadcxx/sysc-terminal/internal/wayland/layershell"
	"github.com/Nomadcxx/sysc-terminal/internal/wayland/viewporter"
	"github.com/Nomadcxx/sysc-wayland/client"
	"golang.org/x/sys/unix"
)

const (
	maxWaylandVersion = 6
	controlQueueSize  = 16
	startupTimeout    = 5 * time.Second
)

var (
	ErrOwnerBusy   = errors.New("wayland: control queue is full")
	ErrOwnerClosed = errors.New("wayland: owner is closed")
)

type Config struct {
	Output     string
	Effect     string
	Theme      string
	Artwork    string
	Font       string
	BlurRadius int
	// FPS caps the tick rate. Zero means MaxFPS. Out-of-range values are
	// clamped, so a hand-edited config cannot exceed the CPU budget.
	FPS int
}

type ControlOp uint8

const (
	ControlStatus ControlOp = iota
	ControlPause
	ControlChange
	ControlReset
	ControlStop
	// ControlFPS is last so the existing op values never shift.
	ControlFPS
)

type ControlRequest struct {
	Op     ControlOp
	ID     string
	Theme  string
	File   string
	Paused bool
	// FPS is the requested rate for ControlFPS; zero asks for the current one.
	FPS   int
	Reply chan ControlReply
}

type ControlReply struct {
	Playing bool
	ID      string
	Theme   string
	FPS     int
	Err     error
}

type outputBinding struct {
	global   uint32
	version  uint32
	proxy    *client.Output
	name     string
	scale120 int
}

type pendingConfigure struct {
	width  int
	height int
}

type layoutRequest struct {
	width    int
	height   int
	scale120 int
}

type Owner struct {
	cfg        Config
	worker     *effectWorker
	rasterizer *raster.Rasterizer

	controls   chan ControlRequest
	done       chan struct{}
	finishOnce sync.Once
	started    atomic.Bool
	wakeMu     sync.Mutex
	wakeRead   int
	wakeWrite  int

	display        *client.Display
	ctx            *client.Context
	registry       *client.Registry
	compositor     *client.Compositor
	shm            *client.Shm
	layerShell     *layershell.ZwlrLayerShellV1
	viewporter     *viewporter.WpViewporter
	scaleManager   *fractionalscale.WpFractionalScaleManagerV1
	outputs        map[uint32]*outputBinding
	selected       *outputBinding
	selectedGlobal uint32
	argb           bool
	bindErr        error
	fatal          error
	displayLost    bool

	surface       *client.Surface
	layer         *layershell.ZwlrLayerSurfaceV1
	viewport      *viewporter.WpViewport
	fractional    *fractionalscale.WpFractionalScaleV1
	frameCallback *client.Callback
	// compositorVersion is the wl_compositor version the surface inherits.
	// wl_surface.damage_buffer arrived in version 4.
	compositorVersion int
	// damageDebug reports the size of the damage of every frame. The
	// numbers are the point of the change, so they have to be readable on a
	// live session.
	damageDebug bool

	configure      *pendingConfigure
	preferredScale bool
	scale120       int
	logicalWidth   int
	logicalHeight  int
	geometry       GridGeometry
	configured     bool
	pendingLayout  *layoutRequest
	current        *bufferGeneration
	retired        []*bufferGeneration
	released       bool
	latest         workerResult
	hasLatest      bool
	pendingPaint   bool
	damage         damageTracker

	effectID     string
	theme        string
	paused       bool
	fps          int
	lastTick     time.Time
	tickPending  bool
	tickDeferred bool // retry a due tick after the worker queue becomes available
	pending      map[chan workerAck]chan ControlReply
	fatalOnAck   map[chan workerAck]bool
	stopping     bool
	ready        bool
}

func NewOwner(cfg Config) (*Owner, error) {
	if cfg.BlurRadius < 0 || cfg.BlurRadius > raster.MaxBlurRadius {
		return nil, errors.New("wayland: blur must be in 0..64")
	}
	if cfg.Output == "" {
		return nil, errors.New("wayland: output is required")
	}
	if cfg.Effect == "" {
		cfg.Effect = "fire"
	}
	if cfg.Theme == "" {
		cfg.Theme = "nord"
	}
	var initial *effect.Effect
	var err error
	if cfg.Artwork != "" {
		initial, err = effect.NewFromFile(cfg.Effect, cfg.Theme, effect.MinimumCols, effect.MinimumRows, cfg.Artwork)
	} else {
		initial, err = effect.New(cfg.Effect, cfg.Theme, effect.MinimumCols, effect.MinimumRows, "")
	}
	if err != nil {
		return nil, err
	}
	fontPath, err := findFont(cfg.Font)
	if err != nil {
		return nil, err
	}
	rz, err := raster.Open(fontPath, 12)
	if err != nil {
		return nil, fmt.Errorf("wayland: open font %q: %w", fontPath, err)
	}
	fds := []int{0, 0}
	if err := unix.Pipe2(fds, unix.O_CLOEXEC|unix.O_NONBLOCK); err != nil {
		return nil, fmt.Errorf("wayland: wake pipe: %w", err)
	}
	o := &Owner{
		cfg: cfg, rasterizer: rz, controls: make(chan ControlRequest, controlQueueSize),
		done: make(chan struct{}), wakeRead: fds[0], wakeWrite: fds[1],
		outputs: make(map[uint32]*outputBinding), scale120: 120,
		effectID: cfg.Effect, theme: cfg.Theme, fps: frameRate(cfg.FPS),
		pending:    make(map[chan workerAck]chan ControlReply),
		fatalOnAck: make(map[chan workerAck]bool),
	}
	o.worker = newEffectWorker(initial, cfg.Effect, cfg.Theme, o.Wake)
	o.damageDebug = os.Getenv(damageDebugEnv) != ""
	return o, nil
}

// ponytail: an ordered list of braille-capable monospace faces across distro
// layouts, then a walk of the roots; ask fontconfig (`fc-match -f %{file}
// monospace`) if a user-configured face is ever required. Ceiling: the walk can
// land on a mono face without braille, which paints blank effect cells.
var fontRoots = []string{
	"/usr/share/fonts",
	"/usr/local/share/fonts",
	"/run/current-system/sw/share/fonts",
}

var fontCandidates = []string{
	"TTF/JetBrainsMonoNerdFont-Regular.ttf",
	"TTF/JetBrainsMono-Regular.ttf",
	"truetype/dejavu/DejaVuSansMono.ttf",
	"truetype/noto/NotoSansMono-Regular.ttf",
	"opentype/noto/NotoSansMono-Regular.ttf",
	"noto/NotoSansMono-Regular.ttf",
}

func findFont(explicit string) (string, error) {
	if explicit != "" {
		fi, err := os.Stat(explicit)
		if err != nil {
			return "", err
		}
		if !fi.Mode().IsRegular() {
			return "", fmt.Errorf("wayland: font %q is not a regular file", explicit)
		}
		return explicit, nil
	}
	tried := make([]string, 0, len(fontRoots)*len(fontCandidates))
	for _, root := range fontRoots {
		for _, name := range fontCandidates {
			path := filepath.Join(root, name)
			tried = append(tried, path)
			if isRegularFile(path) {
				return path, nil
			}
		}
	}
	for _, root := range fontRoots {
		if path, ok := walkMonoFont(root); ok {
			return path, nil
		}
	}
	return "", fmt.Errorf("wayland: no supported font found; tried %v", tried)
}

func isRegularFile(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().IsRegular()
}

func walkMonoFont(root string) (string, bool) {
	// ponytail: prefer a "mono" name, but mono faces are not named that way
	// (Iosevka, FiraCode, Hack), so any font file is the fallback.
	var monoNamed, anyFont string
	filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if path != root && strings.HasPrefix(d.Name(), ".") {
				return fs.SkipDir
			}
			return nil
		}
		switch strings.ToLower(filepath.Ext(path)) {
		case ".ttf", ".otf", ".ttc":
		default:
			return nil
		}
		if anyFont == "" {
			anyFont = path
		}
		if strings.Contains(strings.ToLower(d.Name()), "mono") {
			monoNamed = path
			return fs.SkipAll
		}
		return nil
	})
	if monoNamed != "" {
		return monoNamed, true
	}
	return anyFont, anyFont != ""
}

func (o *Owner) Wake() {
	if o == nil {
		return
	}
	o.wakeMu.Lock()
	defer o.wakeMu.Unlock()
	if o.wakeWrite < 0 {
		return
	}
	_, _ = unix.Write(o.wakeWrite, []byte{1})
}

func (o *Owner) Submit(req ControlRequest) error {
	if o == nil {
		return ErrOwnerClosed
	}
	select {
	case <-o.done:
		return ErrOwnerClosed
	default:
	}
	select {
	case <-o.done:
		return ErrOwnerClosed
	case o.controls <- req:
		o.Wake()
		return nil
	default:
		return ErrOwnerBusy
	}
}

func (o *Owner) Done() <-chan struct{} { return o.done }

func (o *Owner) Close() { o.finish() }

func (o *Owner) finish() {
	o.finishOnce.Do(func() {
		close(o.done)
		if o.worker != nil {
			o.worker.close()
		}
		o.wakeMu.Lock()
		defer o.wakeMu.Unlock()
		if o.wakeRead >= 0 {
			_ = unix.Close(o.wakeRead)
			o.wakeRead = -1
		}
		if o.wakeWrite >= 0 {
			_ = unix.Close(o.wakeWrite)
			o.wakeWrite = -1
		}
	})
}

func (o *Owner) Run(ctx context.Context, ready func()) (err error) {
	select {
	case <-o.done:
		return ErrOwnerClosed
	default:
	}
	if !o.started.CompareAndSwap(false, true) {
		return errors.New("wayland: owner can run only once")
	}
	defer o.finish()
	defer func() {
		if cleanupErr := o.cleanup(); err == nil && cleanupErr != nil {
			err = HandleDisplayLost(cleanupErr)
		}
	}()
	if err = o.connect(); err != nil {
		return err
	}
	if err = o.setupSurface(); err != nil {
		return err
	}
	return o.loop(ctx, ready)
}

func (o *Owner) connect() error {
	display, err := client.Connect("")
	if err != nil {
		return fmt.Errorf("wayland: connect: %w", err)
	}
	o.display = display
	o.ctx = display.Context()
	display.SetErrorHandler(func(e client.DisplayErrorEvent) {
		var objectID uint32
		if e.ObjectId != nil {
			objectID = e.ObjectId.ID()
		}
		o.fatal = fmt.Errorf("wl_display.error object=%d code=%d: %s", objectID, e.Code, e.Message)
	})
	registry, err := display.GetRegistry()
	if err != nil {
		return fmt.Errorf("wayland: get registry: %w", err)
	}
	o.registry = registry
	registry.SetGlobalHandler(func(e client.RegistryGlobalEvent) {
		if o.bindErr == nil {
			o.bindErr = o.bindGlobal(e)
		}
	})
	registry.SetGlobalRemoveHandler(func(e client.RegistryGlobalRemoveEvent) {
		if selected, ok := o.outputs[e.Name]; ok {
			if e.Name == o.selectedGlobal || selected.name == o.cfg.Output {
				o.fatal = fmt.Errorf("wayland: output %s disconnected", o.cfg.Output)
			}
			delete(o.outputs, e.Name)
		}
	})
	if err := display.Roundtrip(); err != nil {
		return HandleDisplayLost(err)
	}
	if o.bindErr != nil {
		return o.bindErr
	}
	if err := display.Roundtrip(); err != nil {
		return HandleDisplayLost(err)
	}
	if o.bindErr != nil {
		return o.bindErr
	}
	if o.fatal != nil {
		return HandleDisplayLost(o.fatal)
	}
	if o.compositor == nil || o.shm == nil || o.layerShell == nil || o.viewporter == nil || o.scaleManager == nil {
		return fmt.Errorf("wayland: compositor missing required globals")
	}
	if !o.argb {
		return errors.New("wayland: compositor does not support wl_shm ARGB8888")
	}
	var matches []*outputBinding
	for _, output := range o.outputs {
		if output.name == o.cfg.Output {
			matches = append(matches, output)
		}
	}
	if len(matches) != 1 {
		return fmt.Errorf("wayland: output %q matched %d outputs", o.cfg.Output, len(matches))
	}
	o.selected = matches[0]
	o.selectedGlobal = o.selected.global
	o.scale120 = o.selected.scale120
	if o.scale120 <= 0 {
		o.scale120 = 120
	}
	return nil
}

func (o *Owner) bindGlobal(e client.RegistryGlobalEvent) error {
	bind := func(proxy client.Proxy, maximum uint32) error {
		if e.Version == 0 {
			return fmt.Errorf("wayland: %s advertised version zero", e.Interface)
		}
		return o.registry.Bind(e.Name, e.Interface, min(e.Version, maximum), proxy)
	}
	switch e.Interface {
	case "wl_compositor":
		if o.compositor == nil {
			p := client.NewCompositor(o.ctx)
			if err := bind(p, maxWaylandVersion); err != nil {
				return err
			}
			o.compositor = p
			// A surface inherits the version of the compositor that made it.
			o.compositorVersion = int(min(e.Version, maxWaylandVersion))
		}
	case "wl_shm":
		if o.shm == nil {
			p := client.NewShm(o.ctx)
			if err := bind(p, 1); err != nil {
				return err
			}
			p.SetFormatHandler(func(e client.ShmFormatEvent) {
				if uint32(e.Format) == formatARGB8888 {
					o.argb = true
				}
			})
			o.shm = p
		}
	case "zwlr_layer_shell_v1":
		if o.layerShell == nil {
			p := layershell.NewZwlrLayerShellV1(o.ctx)
			if err := bind(p, 5); err != nil {
				return err
			}
			o.layerShell = p
		}
	case "wp_viewporter":
		if o.viewporter == nil {
			p := viewporter.NewWpViewporter(o.ctx)
			if err := bind(p, 1); err != nil {
				return err
			}
			o.viewporter = p
		}
	case "wp_fractional_scale_manager_v1":
		if o.scaleManager == nil {
			p := fractionalscale.NewWpFractionalScaleManagerV1(o.ctx)
			if err := bind(p, 1); err != nil {
				return err
			}
			o.scaleManager = p
		}
	case "wl_output":
		if e.Version < 4 {
			return fmt.Errorf("wayland: wl_output v4 required to select %q by name", o.cfg.Output)
		}
		if _, exists := o.outputs[e.Name]; exists {
			return nil
		}
		p := client.NewOutput(o.ctx)
		if err := bind(p, 4); err != nil {
			return err
		}
		output := &outputBinding{global: e.Name, version: min(e.Version, 4), proxy: p, scale120: 120}
		p.SetNameHandler(func(e client.OutputNameEvent) { output.name = e.Name })
		p.SetScaleHandler(func(e client.OutputScaleEvent) {
			if e.Factor <= 0 {
				o.fatal = fmt.Errorf("wayland: output %s has invalid integer scale %d", output.name, e.Factor)
				return
			}
			output.scale120 = int(e.Factor) * 120
			if output.global == o.selectedGlobal && !o.preferredScale && o.logicalWidth > 0 && o.logicalHeight > 0 {
				o.scale120 = output.scale120
				o.pendingLayout = &layoutRequest{width: o.logicalWidth, height: o.logicalHeight, scale120: o.scale120}
			}
		})
		o.outputs[e.Name] = output
	}
	return nil
}

func (o *Owner) setupSurface() error {
	surface, err := o.compositor.CreateSurface()
	if err != nil {
		return fmt.Errorf("wayland: create surface: %w", err)
	}
	o.surface = surface
	layer, err := o.layerShell.GetLayerSurface(surface, o.selected.proxy, uint32(LayerSpec.Layer), LayerSpec.Namespace)
	if err != nil {
		return fmt.Errorf("wayland: create layer surface: %w", err)
	}
	o.layer = layer
	viewport, err := o.viewporter.GetViewport(surface)
	if err != nil {
		return fmt.Errorf("wayland: create viewport: %w", err)
	}
	o.viewport = viewport
	fractional, err := o.scaleManager.GetFractionalScale(surface)
	if err != nil {
		return fmt.Errorf("wayland: get fractional scale: %w", err)
	}
	o.fractional = fractional
	fractional.SetPreferredScaleHandler(func(e fractionalscale.WpFractionalScaleV1PreferredScaleEvent) {
		if e.Scale == 0 || e.Scale > math.MaxInt32 {
			o.fatal = fmt.Errorf("wayland: invalid preferred scale %d/120", e.Scale)
			return
		}
		changed := int(e.Scale) != o.scale120 || !o.preferredScale
		o.scale120 = int(e.Scale)
		o.preferredScale = true
		if changed && o.logicalWidth > 0 && o.logicalHeight > 0 {
			o.pendingLayout = &layoutRequest{width: o.logicalWidth, height: o.logicalHeight, scale120: o.scale120}
		}
	})
	layer.SetConfigureHandler(func(e layershell.ZwlrLayerSurfaceV1ConfigureEvent) {
		if err := layer.AckConfigure(e.Serial); err != nil {
			o.fatal = fmt.Errorf("wayland: ack configure: %w", err)
			return
		}
		if e.Width > math.MaxInt32 || e.Height > math.MaxInt32 {
			o.fatal = fmt.Errorf("wayland: configured size %dx%d exceeds int32", e.Width, e.Height)
			return
		}
		o.configure = &pendingConfigure{width: int(e.Width), height: int(e.Height)}
	})
	layer.SetClosedHandler(func(layershell.ZwlrLayerSurfaceV1ClosedEvent) {
		o.fatal = errors.New("wayland: layer surface was closed")
	})
	region, err := o.compositor.CreateRegion()
	if err != nil {
		return fmt.Errorf("wayland: create empty input region: %w", err)
	}
	if err := surface.SetInputRegion(region); err != nil {
		_ = region.Destroy()
		return fmt.Errorf("wayland: set empty input region: %w", err)
	}
	if err := region.Destroy(); err != nil {
		return fmt.Errorf("wayland: destroy input region: %w", err)
	}
	if err := layer.SetSize(uint32(LayerSpec.Width), uint32(LayerSpec.Height)); err != nil {
		return err
	}
	if err := layer.SetAnchor(LayerSpec.Anchor); err != nil {
		return err
	}
	if err := layer.SetExclusiveZone(LayerSpec.ExclusiveZone); err != nil {
		return err
	}
	if err := layer.SetKeyboardInteractivity(uint32(LayerSpec.Keyboard)); err != nil {
		return err
	}
	if err := surface.Commit(); err != nil {
		return fmt.Errorf("wayland: initial surface commit: %w", err)
	}
	return nil
}

func (o *Owner) loop(ctx context.Context, ready func()) error {
	deadline := time.Now().Add(startupTimeout)
	for {
		if ctx.Err() != nil || o.stopping {
			return nil
		}
		if o.fatal != nil {
			return HandleDisplayLost(o.fatal)
		}
		if err := o.waitAndDispatch(deadline); err != nil {
			return err
		}
		if ctx.Err() != nil || o.stopping {
			return nil
		}
		if o.fatal != nil {
			return HandleDisplayLost(o.fatal)
		}
		if err := o.drainControls(); err != nil {
			return err
		}
		if o.stopping {
			return nil
		}
		if err := o.drainWorker(); err != nil {
			return err
		}
		o.retryDeferredTick()
		if o.released {
			released := o.released
			o.released = false
			o.collectRetired()
			if ShouldRetryPaint(released, o.pendingPaint, o.configured && o.pendingLayout == nil) {
				if err := o.paintLatest(); err != nil {
					return err
				}
			}
		}
		if err := o.applyPendingLayout(); err != nil {
			return err
		}
		if !o.ready && time.Now().After(deadline) {
			return errors.New("wayland: timed out waiting for first configured frame")
		}
		if o.ready && ready != nil {
			ready()
			ready = nil
		}
	}
}

func (o *Owner) waitAndDispatch(deadline time.Time) error {
	waylandFD := -1
	if err := o.ctx.ControlFD(func(fd int) error { waylandFD = fd; return nil }); err != nil {
		return HandleDisplayLost(err)
	}
	pollDeadline := deadline
	if o.ready {
		pollDeadline = o.tickDeadline()
	}
	timeout := -1
	if !pollDeadline.IsZero() {
		remaining := time.Until(pollDeadline)
		if remaining <= 0 {
			timeout = 0
		} else {
			// Poll uses whole milliseconds; round up so a tick never fires early.
			timeout = int((remaining-1)/time.Millisecond) + 1
		}
	}
	fds := []unix.PollFd{{Fd: int32(waylandFD), Events: unix.POLLIN}, {Fd: int32(o.wakeRead), Events: unix.POLLIN}}
	n, err := unix.Poll(fds, timeout)
	if errors.Is(err, unix.EINTR) {
		return nil
	}
	if err != nil {
		o.displayLost = true
		return HandleDisplayLost(err)
	}
	if n == 0 {
		if o.ready {
			o.onFrame(time.Now())
		}
		return nil
	}
	if fds[1].Revents&unix.POLLIN != 0 {
		var buf [256]byte
		for {
			n, err := unix.Read(o.wakeRead, buf[:])
			if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK) {
				break
			}
			if err != nil {
				break
			}
			if n == 0 {
				break
			}
		}
	}
	if fds[0].Revents&(unix.POLLERR|unix.POLLHUP|unix.POLLNVAL) != 0 {
		o.displayLost = true
		return HandleDisplayLost(errors.New("Wayland display fd closed"))
	}
	if fds[0].Revents&unix.POLLIN != 0 {
		if err := o.ctx.Dispatch(); err != nil {
			o.displayLost = true
			return HandleDisplayLost(err)
		}
	}
	return nil
}

func (o *Owner) drainControls() error {
	for {
		select {
		case req := <-o.controls:
			if err := o.handleControl(req); err != nil {
				return err
			}
			if o.stopping {
				return nil
			}
		default:
			return nil
		}
	}
}

func (o *Owner) handleControl(req ControlRequest) error {
	if req.Reply == nil {
		req.Reply = make(chan ControlReply, 1)
	}
	switch req.Op {
	case ControlStatus:
		o.reply(req.Reply, ControlReply{Playing: !o.paused, ID: o.effectID, Theme: o.theme, FPS: o.fps})
	case ControlFPS:
		// FPS 0 asks for the current rate. A new rate only changes the tick
		// gate: no worker round-trip, no reset of the effect, and no resume.
		if req.FPS == 0 {
			o.reply(req.Reply, ControlReply{FPS: o.fps})
			break
		}
		if req.FPS < MinFPS || req.FPS > MaxFPS {
			o.reply(req.Reply, ControlReply{FPS: o.fps, Err: ErrFPSRange})
			break
		}
		o.fps = req.FPS
		o.reply(req.Reply, ControlReply{FPS: o.fps})
	case ControlPause, ControlChange, ControlReset:
		workerReply := make(chan workerAck, 1)
		workerReq := workerRequest{reply: workerReply}
		switch req.Op {
		case ControlPause:
			workerReq.op, workerReq.paused = workerPause, req.Paused
		case ControlChange:
			workerReq.op, workerReq.id, workerReq.theme, workerReq.file = workerChange, req.ID, req.Theme, req.File
		case ControlReset:
			workerReq.op = workerReset
		}
		if !o.worker.submit(workerReq) {
			o.reply(req.Reply, ControlReply{Err: ErrOwnerBusy})
			return nil
		}
		if req.Op == ControlPause && req.Paused {
			o.paused = true
			o.lastTick = time.Time{}
			if err := o.armFrameOnly(); err != nil {
				return err
			}
		}
		o.pending[workerReply] = req.Reply
	case ControlStop:
		o.reply(req.Reply, ControlReply{})
		o.stopping = true
	default:
		o.reply(req.Reply, ControlReply{Err: errors.New("wayland: unknown control request")})
	}
	return nil
}

func (o *Owner) drainWorker() error {
	for {
		select {
		case frame := <-o.worker.frames:
			if frame.err != nil {
				return fmt.Errorf("wayland: effect frame: %w", frame.err)
			}
			if frame.grid == nil {
				continue
			}
			o.latest, o.hasLatest = frame, true
			o.pendingPaint = true
			o.effectID, o.theme = frame.id, frame.theme
			if o.configured && o.pendingLayout == nil {
				if err := o.paintLatest(); err != nil {
					return err
				}
			}
		case ack := <-o.worker.acks:
			if ack.op == workerTick {
				o.tickPending = false
			}
			if ack.reply == nil {
				continue
			}
			reply, tracked := o.pending[ack.reply]
			if !tracked {
				continue
			}
			delete(o.pending, ack.reply)
			if o.fatalOnAck[ack.reply] {
				delete(o.fatalOnAck, ack.reply)
				if ack.err != nil {
					return fmt.Errorf("wayland: resize effect: %w", ack.err)
				}
				continue
			}
			if ack.err == nil {
				switch ack.op {
				case workerPause:
					o.paused = ack.paused
					o.lastTick = time.Time{}
					if err := o.armFrameOnly(); err != nil {
						return err
					}
				case workerChange:
					o.effectID, o.theme = ack.id, ack.theme
				}
			}
			if reply != nil {
				o.reply(reply, ControlReply{Playing: !o.paused, ID: o.effectID, Theme: o.theme, Err: ack.err})
			}
		default:
			return nil
		}
	}
}

func (o *Owner) reply(ch chan ControlReply, reply ControlReply) {
	select {
	case ch <- reply:
	default:
	}
}

// control runs one request and returns the reply instead of handing it to a
// channel, so the ops that answer on the owner goroutine (status, fps) are
// testable without a goroutine.
func (o *Owner) control(req ControlRequest) ControlReply {
	ch := make(chan ControlReply, 1)
	req.Reply = ch
	if err := o.handleControl(req); err != nil {
		return ControlReply{Err: err}
	}
	return <-ch
}

func (o *Owner) applyPendingLayout() error {
	if o.configure != nil {
		o.pendingLayout = &layoutRequest{width: o.configure.width, height: o.configure.height, scale120: o.scale120}
		o.configure = nil
	}
	// The first frame does not wait for a preferred scale. The protocol lets a
	// compositor send one only after the surface is on an output, and it gets
	// there with this frame: waiting for it timed out on sysc-compositor. The
	// output's own scale stands in, and a later preferred scale lays out again.
	if o.pendingLayout == nil {
		return nil
	}
	layout := *o.pendingLayout
	layout.scale120 = o.scale120
	if layout.width <= 0 || layout.height <= 0 || layout.scale120 <= 0 {
		return fmt.Errorf("wayland: invalid configured layout %dx%d at %d/120", layout.width, layout.height, layout.scale120)
	}
	pixelSize, err := PixelSize(12, layout.scale120)
	if err != nil {
		return err
	}
	if err := o.rasterizer.SetPixelSize(pixelSize); err != nil {
		return err
	}
	cellW, cellH := o.rasterizer.CellSize()
	geometry, err := ConfiguredGrid(layout.width, layout.height, layout.scale120, cellW, cellH)
	if err != nil {
		return err
	}
	if err := o.viewport.SetDestination(int32(layout.width), int32(layout.height)); err != nil {
		return fmt.Errorf("wayland: set viewport destination: %w", err)
	}
	if err := o.surface.Commit(); err != nil {
		return fmt.Errorf("wayland: commit configured surface: %w", err)
	}
	old := o.geometry
	geometryChanged := !o.configured || geometry.PixelWidth != old.PixelWidth || geometry.PixelHeight != old.PixelHeight
	gridChanged := !o.configured || geometry.Cols != old.Cols || geometry.Rows != old.Rows || geometry.CellWidth != old.CellWidth || geometry.CellHeight != old.CellHeight
	if geometryChanged {
		generation, err := newBufferGeneration(o, o.shm, geometry.PixelWidth, geometry.PixelHeight)
		if err != nil {
			return err
		}
		if o.current != nil {
			o.current.retired = true
			if o.current.inUse() {
				o.retired = append(o.retired, o.current)
			} else if err := o.current.destroy(); err != nil {
				_ = generation.destroy()
				return err
			}
		}
		o.current = generation
	}
	o.geometry, o.logicalWidth, o.logicalHeight = geometry, layout.width, layout.height
	o.scale120 = layout.scale120
	o.configured = true
	o.pendingLayout = nil
	if o.current != nil {
		o.current.resetHistory()
	}
	// The buffer history is gone, so the next frame repaints everything. The
	// compositor still holds the old frame, which has to be damaged in full.
	o.damage.reset()
	if gridChanged {
		ack := make(chan workerAck, 1)
		if !o.worker.submit(workerRequest{op: workerResize, cols: geometry.Cols, rows: geometry.Rows, cellW: cellW, cellH: cellH, reply: ack}) {
			return ErrOwnerBusy
		}
		o.pending[ack] = nil
		o.fatalOnAck[ack] = true
	}
	if o.hasLatest {
		o.pendingPaint = true
		return o.paintLatest()
	}
	return nil
}

func (o *Owner) paintLatest() error {
	if !o.configured || !o.hasLatest || o.current == nil || o.latest.grid == nil ||
		!gridMatchesGeometry(o.latest.grid.Cols, o.latest.grid.Rows, o.geometry) {
		return nil
	}
	slot := o.current.freeSlot()
	if slot < 0 {
		return nil
	}
	g := o.current
	blurred := g.blur != nil
	if blurred {
		w, h := o.geometry.PixelWidth, o.geometry.PixelHeight
		if err := o.rasterizer.DrawChanged(o.latest.grid, g.canvasGrid, g.canvas, w, h, w*4); err != nil {
			return err
		}
		g.canvasGrid = o.latest.grid
		if err := g.blur.Draw(g.pixels(slot), g.canvas, w*4); err != nil {
			return err
		}
	} else {
		if err := o.rasterizer.DrawChanged(o.latest.grid, g.lastGrid[slot], g.pixels(slot), g.width, g.height, g.stride); err != nil {
			return err
		}
		g.lastGrid[slot] = o.latest.grid
	}
	if frameCallbackActionFor(o.paused, o.frameCallback != nil) == requestFrameCallback {
		cb, err := o.surface.Frame()
		if err != nil {
			return fmt.Errorf("wayland: request frame callback: %w", err)
		}
		o.frameCallback = cb
		cb.SetDoneHandler(func(client.CallbackDoneEvent) {
			_ = cb.Destroy()
			o.frameCallback = nil
			o.onFrame(time.Now())
		})
	}
	if err := o.surface.Attach(o.current.buffers[slot], 0, 0); err != nil {
		return fmt.Errorf("wayland: attach buffer: %w", err)
	}
	// Damage covers what changed since the last commit, not the whole
	// surface: the compositor only repaints the rectangles it is given.
	rects, full := o.damage.plan(o.rasterizer, o.latest.grid, blurred, g.width, g.height)
	if err := o.sendDamage(rects, full, g.width, g.height); err != nil {
		return fmt.Errorf("wayland: damage surface: %w", err)
	}
	o.current.busy[slot] = true
	if err := o.surface.Commit(); err != nil {
		o.current.busy[slot] = false
		return fmt.Errorf("wayland: commit frame: %w", err)
	}
	o.damage.commit(o.latest.grid)
	if !o.ready {
		o.ready = true
	}
	o.pendingPaint = false
	return nil
}

// maxDamageRects bounds the number of damage rectangles one frame may send.
//
// Every request is one write to the compositor socket, so the bound keeps the
// protocol cost of a frame at a few percent of a core: 1024 rectangles cost
// about 25 ms of CPU per second at 20 frames per second, measured on the
// reference machine.
//
// The bound is above what the effects need at 3440x1440: the busiest of them
// asks for 460 rectangles on a bad frame and 641 on the worst effect, so they
// all keep their narrow damage. Only an effect that changes single cells all
// over the surface passes the bound, and that one falls back to the
// whole-surface damage it had before.
const maxDamageRects = 1024

// damageDebugEnv turns on the per frame damage report.
const damageDebugEnv = "SYSC_TERMINAL_DAMAGE_DEBUG"

// sendDamage tells the compositor which part of the frame changed.
//
// wl_surface.damage_buffer takes buffer coordinates, which is what the
// rectangles are in, and needs wl_surface version 4. An older surface only has
// the surface-local damage of version 1, which cannot address the buffer, so
// it keeps the whole-surface damage.
func (o *Owner) sendDamage(rects []image.Rectangle, full bool, bufferWidth, bufferHeight int) error {
	if o.compositorVersion < 4 {
		o.reportDamage(1, bufferWidth*bufferHeight, bufferWidth, bufferHeight)
		return o.surface.Damage(0, 0, int32(o.logicalWidth), int32(o.logicalHeight))
	}
	if full || len(rects) > maxDamageRects {
		o.reportDamage(1, bufferWidth*bufferHeight, bufferWidth, bufferHeight)
		return o.surface.DamageBuffer(0, 0, int32(bufferWidth), int32(bufferHeight))
	}
	area := 0
	for _, rect := range rects {
		if rect.Empty() {
			continue
		}
		area += rect.Dx() * rect.Dy()
		if err := o.surface.DamageBuffer(int32(rect.Min.X), int32(rect.Min.Y), int32(rect.Dx()), int32(rect.Dy())); err != nil {
			return err
		}
	}
	o.reportDamage(len(rects), area, bufferWidth, bufferHeight)
	return nil
}

// reportDamage prints how much of the surface a frame damaged.
func (o *Owner) reportDamage(rects, area, bufferWidth, bufferHeight int) {
	if !o.damageDebug {
		return
	}
	total := bufferWidth * bufferHeight
	share := 0.0
	if total > 0 {
		share = 100 * float64(area) / float64(total)
	}
	fmt.Fprintf(os.Stderr, "damage: %d rectangles, %.2f%% of %dx%d\n", rects, share, bufferWidth, bufferHeight)
}

func (o *Owner) onFrame(now time.Time) {
	if o.paused || o.stopping {
		o.tickDeferred = false
		return
	}
	if o.tickPending || o.frameCallback != nil {
		return
	}
	if ShouldAdvance(o.lastTick, now, TickInterval(o.fps, o.cfg.BlurRadius)) {
		elapsed := 50 * time.Millisecond
		if !o.lastTick.IsZero() {
			elapsed = now.Sub(o.lastTick)
		}
		if o.worker.submit(workerRequest{op: workerTick, elapsed: elapsed}) {
			o.tickPending = true
			o.lastTick = now
			o.tickDeferred = false
			return
		}
		o.tickDeferred = true
		return
	}
	// The next poll sleeps to lastTick + TickInterval. Re-arming a frame
	// callback here would require an empty surface commit.
	o.tickDeferred = false
}

// tickDeadline provides one poll timeout while no compositor callback is pending.
// A pending callback gates ticks on outputs that Niri has throttled while hidden.
func (o *Owner) tickDeadline() time.Time {
	if !o.ready || o.paused || o.stopping || o.tickPending || o.tickDeferred ||
		o.frameCallback != nil || o.lastTick.IsZero() {
		return time.Time{}
	}
	return o.lastTick.Add(TickInterval(o.fps, o.cfg.BlurRadius))
}

// retryDeferredTick waits for a worker wake instead of polling a full queue at 0ms.
func (o *Owner) retryDeferredTick() {
	if !o.tickDeferred || o.paused || o.stopping || o.tickPending || o.frameCallback != nil {
		return
	}
	o.tickDeferred = false
	o.onFrame(time.Now())
}

func (o *Owner) armFrameOnly() error {
	switch frameCallbackActionFor(o.paused, o.frameCallback != nil) {
	case cancelFrameCallback:
		_ = o.frameCallback.Destroy()
		o.frameCallback = nil
		return nil
	case keepFrameCallback:
		return nil
	}
	if o.surface == nil {
		return nil
	}
	cb, err := o.surface.Frame()
	if err != nil {
		return fmt.Errorf("wayland: request frame callback: %w", err)
	}
	o.frameCallback = cb
	cb.SetDoneHandler(func(client.CallbackDoneEvent) {
		_ = cb.Destroy()
		o.frameCallback = nil
		o.onFrame(time.Now())
	})
	if err := o.surface.Commit(); err != nil {
		return fmt.Errorf("wayland: commit frame callback: %w", err)
	}
	return nil
}

func (o *Owner) collectRetired() {
	retained := o.retired[:0]
	for _, generation := range o.retired {
		if generation.inUse() {
			retained = append(retained, generation)
		} else {
			_ = generation.destroy()
		}
	}
	o.retired = retained
}

func (o *Owner) cleanup() error {
	if o.display == nil {
		return nil
	}
	var cleanupErr error
	if o.surface != nil && !o.displayLost && o.ctx != nil {
		if o.ready {
			if err := o.surface.Attach(nil, 0, 0); err != nil {
				cleanupErr = err
			} else if err := o.surface.Commit(); err != nil {
				cleanupErr = err
			} else if err := o.display.Roundtrip(); err != nil {
				cleanupErr = err
			}
		}
	}
	if o.frameCallback != nil {
		_ = o.frameCallback.Destroy()
		o.frameCallback = nil
	}
	if o.current != nil {
		if err := o.current.destroy(); cleanupErr == nil {
			cleanupErr = err
		}
		o.current = nil
	}
	for _, generation := range o.retired {
		if err := generation.destroy(); cleanupErr == nil {
			cleanupErr = err
		}
	}
	o.retired = nil
	if o.layer != nil {
		_ = o.layer.Destroy()
	}
	if o.viewport != nil {
		_ = o.viewport.Destroy()
	}
	if o.fractional != nil {
		_ = o.fractional.Destroy()
	}
	if o.surface != nil {
		_ = o.surface.Destroy()
	}
	for _, output := range o.outputs {
		if output.version >= 3 {
			_ = output.proxy.Release()
		}
	}
	if o.layerShell != nil {
		_ = o.layerShell.Destroy()
	}
	if o.viewporter != nil {
		_ = o.viewporter.Destroy()
	}
	if o.scaleManager != nil {
		_ = o.scaleManager.Destroy()
	}
	if o.compositor != nil {
		_ = o.compositor.Destroy()
	}
	if o.registry != nil {
		_ = o.registry.Destroy()
	}
	_ = o.display.Destroy()
	if err := o.ctx.Close(); cleanupErr == nil {
		cleanupErr = err
	}
	o.display = nil
	return cleanupErr
}
