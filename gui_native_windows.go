//go:build windows

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"github.com/lxn/walk"
	"github.com/lxn/win"

	"github.com/xhwarp/warp-client/internal/core"
)

// guiNativeAvailable reports that this platform builds a native window.
const guiNativeAvailable = true

// fonts is the whole type ramp plus a monospace face for the log console. The
// palettes live in gui_theme_windows.go.
//
// The numbers in the token names are the ramp's *steps*, not point sizes: the
// real size of every face is fontSpecs' pt value times the window scale, so a
// maximised window enlarges type with the cards instead of leaving 9pt text
// swimming in a 1.5x layout. Steps are spaced by role (caption 9 / label 10 /
// body 11 / value 17 / title 15), which is what keeps the cards looking
// related instead of hand-sized.
type fonts struct {
	f8, f9, f10, f10b, f11b, f12b, f12, f13, f13b, f14, f15, f15b, f16b, f17, f17b, f18b, f22b, f25b, f30b *walk.Font
	fmono, fmonoM, fmonoL, fmonoV                                                                             *walk.Font
}

// fontSpec is one face of the ramp: where to store it, its family and its size
// at window scale 1.0 (the 1080x700 design grid).
type fontSpec struct {
	dst   **walk.Font
	name  string
	pt    int
	style walk.FontStyle
}

// uiFont is the typeface: the Windows UI variant of YaHei is the closest thing
// to the macOS system look that ships with every Chinese Windows install — it
// is lighter and better hinted than plain "Microsoft YaHei".
const uiFont = "Microsoft YaHei UI"
const uiFontFallback = "Microsoft YaHei"

// ---------------------------------------------------------------------------
// Model — mutated only on the GUI thread; workers compute off-thread and hand
// results back through mw.Synchronize.
// ---------------------------------------------------------------------------

type natModel struct {
	proto      string
	outerProto string // WARP-in-WARP outer carrier (wg|awg)
	innerProto string // WARP-in-WARP inner tunnel (wg|awg)
	psiphon    bool   // Psiphon exit switch: base protocol + Psiphon (never for chained protocols)
	openvpn    bool   // OpenVPN (VPN Gate) exit switch; mutually exclusive with Psiphon
	// vpnCountries is the VPN Gate pool grouped by country, for the OpenVPN
	// region dropdown. It is derived from the cached node list, so the popup
	// never offers a country with no node behind it. vpnNodes keeps the full
	// pool so an expanded country can list its relays with measured latency.
	vpnNodes     []vpnGateNode
	vpnCountries []vpnGateCountry
	vpnExpanded  string // country whose node list is open in the popup
	vpnPoolBusy  bool
	vpnPoolNote  string
	// vpnPoolLog is the refresh's own progress log, kept inside the popup so a
	// 刷新节点 run can be watched where it was started instead of sending the
	// user to the 日志 page. Capped by vpnPoolLogMax: it is a live tail, not an
	// archive (the full history already goes to m.logs).
	vpnPoolLog []vpnPoolLogLine
	// vpnPoolAt is when the last refresh line was written; the popup uses it to
	// tell a live run from a finished one.
	vpnPoolAt    time.Time
	vpnScroll    int  // vpnregion popup scroll (rows)
	regionScroll int  // Psiphon region popup scroll (rows)
	vpnProbeBusy bool // latency probe for the cached pool is in flight
	vpnMeasured  bool // the current pool already carries measured latency
	// Progress for the manual test, drawn under the picker header.
	vpnProbeDone  int
	vpnProbeTotal int
	// vpnProbeOK / vpnProbeFail split the finished run so the result line says
	// how many relays actually answered instead of only "12/12 completed",
	// which read as success when every row had failed.
	vpnProbeOK   int
	vpnProbeFail int
	// probeResults keeps this session's measured state per node ID. The pool
	// slice is rebuilt on every refresh (which resets every row to 未检测), so
	// results stored only on the nodes vanished from the list while the header
	// still said "测试完成". Keyed by id, they survive a rebuild.
	probeResults    map[string]probeResult
	vpnProbeCurrent string
	vpnProbeNote    string // scope: 全部 / 指定国家 / 指定节点

	endpoints []cachedEndpoint
	pin       string
	scanFresh bool
	scanAt    time.Time
	// subTestAt is when the last subscription latency test finished; the mode
	// page footer shows it as 上次测试 in subscription mode.
	subTestAt time.Time

	connecting bool
	// cancelling is true between the cancel click and the pipeline returning:
	// the button says "正在取消…" instead of pretending to still connect.
	cancelling bool
	// connectAt is when the current attempt started: the button shows the
	// elapsed seconds, which is what tells a user "it is still working" even
	// between animation frames.
	connectAt time.Time
	working   bool // true while a connect/disconnect goroutine is in flight
	connected bool
	status    clientState
	latency   int64 // live delay ms: through the tunnel, or direct when idle
	samples   []int64
	upRates   []int64 // live throughput samples, bytes/sec (upload)
	downRates []int64 // live throughput samples, bytes/sec (download)
	// Session byte totals and per-direction peaks for the home traffic card.
	// Totals are the core's cumulative counters as of the latest poll; peaks are
	// the largest rate sample seen this session. Both clear with the rate rings
	// on disconnect.
	sessionUp   int64
	sessionDown int64
	peakUp      int64
	peakDown    int64
	// trafficUp/trafficDown/trafficAt hold the previous cumulative counters and
	// the time they were read, so the live rate can be derived as a difference.
	// The core's per-event "up"/"down" is not a rate and must not be painted.
	trafficUp   int64
	trafficDown int64
	trafficAt   time.Time
	// shareBytes is the live per-category byte split from /connections, indexed
	// by the shareCat* constants; shareTotal is their sum. A zero total hides
	// the share panel rather than drawing a fabricated split.
	shareBytes [5]int64
	shareTotal int64
	// homeNodeScroll is the home node dropdown's list offset, in rows.
	homeNodeScroll int

	// The machine's own coordinates, shown on the home tiles while no tunnel
	// is up: the LAN address, and the public IP's country/city.
	localLan  string
	localIP   string
	localCC   string
	localCity string

	logs           []natLog // newest last; capped by addLog
	logRev         uint64   // bumped on appendLog/trimLogs/clear so log page caches stay O(1)
	logFilterRev   uint64
	logFilterKey   string
	logFilterQuery string
	logFiltered    []natLog
	logCountRev    uint64
	logInfoCnt     int
	logWarnCnt     int
	logErrCnt      int

	coreInstalled bool
	coreSize      int64
	coreBusy      bool
	coreVersion   string          // parsed from `mihomo -v` by the capability probe
	capab         map[string]bool // protocol → core can parse its config

	proxyBlocker   string // security suite detected while ProxyWarn is set (banner hint)
	blockerChecked bool   // DetectProxyBlocker ran once (touched only by statusLoop)

	// proxyLost means the session is up but the host proxy no longer points at
	// our port (another client rewrote WinINET). Every browser then goes out
	// directly, so the home page must stop saying 已连接.
	proxyLost bool

	// connFail / connFailMsg / connFailDur describe the last attempt when it
	// failed: the home hero draws the mock's failed state (red ring, 用时 line,
	// 重试 button) from them instead of silently falling back to 未连接, which
	// left the user unable to tell "never tried" from "just failed". Cleared as
	// soon as a new attempt starts or one succeeds.
	connFail    bool
	connFailMsg string
	connFailDur time.Duration

	hover  string
	spin   int
	scroll int // node list scroll (rows)
	// Settings scroll: design-pixel offset into the single settings column and
	// the furthest it may go, both recomputed by the page each paint.
	setScroll    int
	setScrollMax int
	// dropOpen names the currently open dropdown popup ("", "region" or
	// "proto"). One at a time; a click anywhere else closes it.
	dropOpen string
	// ctrlRect records where the control that opened the current dropdown was
	// drawn, so its popup can be anchored to the real rectangle instead of a
	// recomputed guess. The settings rows have per-row control widths (176 for
	// the IP-family box, 148 for the language box, 228 for the domain fields),
	// so an offset table would drift the moment a row changed width — and a
	// popup that opens 60px to the side of its own button reads as a bug.
	ctrlRect walk.Rectangle
	// subPillRect is the subscription pill's box on the node page head. It needs
	// its own field because ctrlRect is overwritten by the 加号 button drawn after
	// it, and the manager popup must open under the pill, not under the plus.
	subPillRect walk.Rectangle

	// Home map card: which half of the 地图/列表 switch is showing, and how far
	// the map is zoomed (0 = whole world, 1 = 1.8x, 2 = 2.8x around the focus).
	mapList  bool
	mapZoom  int
	mapWorld bool // 定位 pressed: frame the whole world instead of the focus
	// Map panning and the focus transition.
	//
	// panLon/panLat are user drags in degrees, added on top of the focus point:
	// dragging the map moves the world under the pointer without changing what
	// the session's focus is, so pressing 定位 snaps straight back.
	panLon, panLat float64
	// Drag state: where the pointer grabbed and what the pan was at that moment.
	mapDrag       bool
	mapDragX      int
	mapDragY      int
	mapDragLon    float64
	mapDragLat    float64
	// Focus animation. fromLon/fromLat are the point the map is leaving,
	// focusAt is when the move started, and the map eases from the old focus to
	// the new one over mapMoveDur so connecting visibly SLIDES instead of
	// cutting to a new frame.
	fromLon, fromLat float64
	focusAt          time.Time
	lastFocusLon     float64
	lastFocusLat     float64
	// aboutScroll is the About page's vertical offset. Its content is taller
	// than the body at every window size the client opens at, and the page had
	// NO scroll state at all — so the rows below the fold were unreachable and
	// the wheel did nothing ("关于页面下拉拉不动").
	aboutScroll int
	aboutMax    int
	// aboutDrag / aboutGrabDY track a press on the About scrollbar's handle.
	aboutDrag   bool
	aboutGrabDY float64
	// vpnCacheTried guards the one-off worker parse of the 2 MB VPN Gate cache.
	vpnCacheTried bool

	// Shell state: which page, which tab inside it, and the node list's own
	// view (search text, filter, sort, how many rows fit).
	page            string
	nodeSearch      string
	nodeFilter      string
	nodeSort        string
	nodeVisibleRows int
	// nodeOnlyUp / nodeOnlyStar are the two "quick" filters beside the region
	// chips on the node page. They live apart from nodeFilter because a region
	// chip and "only reachable" are independent: "亚洲 + 可用" is a real question
	// and one string cannot hold both.
	nodeOnlyUp   bool
	nodeOnlyStar bool

	// Subscription grid: rows that fit, and the largest scroll offset. The
	// wheel uses these instead of the WARP endpoint count in mode B.
	subVisibleRows int
	subMaxScroll   int
	// subTesting marks nodes whose latency test is in flight, so the list can
	// animate 未检测 → 测试中(spinner) → 延迟. Nil when no test is running.
	subTesting map[string]bool
	// subMgrScroll is the subscription-manager popup's list offset, in rows.
	subMgrScroll   int
	logTab         string
	logScroll      int // run-log lines scrolled up from the newest; 0 follows live
	logVisibleRows int // rows the last run-log paint could show
	// logFilter is the level filter pill on the log page: "" (all), "info",
	// "warn" or "err". It is a VIEW filter over the retained lines — the copy and
	// export actions always write the whole session, so filtering the panel can
	// never silently truncate what a user sends in a bug report.
	logFilter string
	// logQuery is the keyword filter typed into the log page's search box. It
	// matches case-insensitively against the message and the level tag.
	logQuery string

	// set is the persisted preference file, kept in the model so every page
	// renders straight from it.
	set       clientSettings
	setDirty  bool // a setting changed while connected: reconnect applies it
	updLatest string
	// updAvail is the version a completed check found to be newer; when it is
	// set the update card's primary button installs it instead of checking.
	updAvail   string
	updChecked bool
	updTime    time.Time
	updBusy    bool
	updNote    string

	// Remote control: this install's code lives in the settings file, and
	// control is the last verdict read from the published stop list. The
	// verdict is cached on disk, so a restart cannot quietly put a stopped
	// client back into service while the network is unreachable.
	control     controlState
	controlBusy bool

	// geoBusy is true while the geo databases the bypass preset needs are
	// downloading, so a second click cannot start a second transfer.
	geoBusy bool

	// scrollDrag is the settings scrollbar's grab state. The wheel alone was
	// the only way to scroll that page, which is what users complained about.
	scrollDrag   bool
	scrollGrabDY float64 // pointer offset inside the thumb, design units

	// connectCancel stops the connect pipeline started by connectAsync. The
	// button stays clickable while connecting, and that click has to do
	// something rather than being swallowed.
	connectCancel context.CancelFunc

	// overlays is the modal stack. Each entry is drawn by the normal paint pass
	// (last, over the page) instead of opening a second window, so prompts
	// share this window's palette and follow a theme switch. See topOverlay.
	overlays []*overlay
}

// topOverlay is the modal currently on screen, or nil.
//
// The overlay is a STACK, not a single slot. Two modals can genuinely coincide:
// a worker goroutine reporting a failure while the first-run notice is still
// up, or a settings save reporting its result underneath the field that was
// just submitted. With one slot the earlier dialog was silently replaced, its
// answer channel never closed, and the nested message loop driving it never
// returned — the window then answered clicks but kept re-entering a pump for a
// dialog that no longer existed. Stacking makes each prompt wait its turn,
// which is what "modal" means.
func (m *natModel) topOverlay() *overlay {
	if len(m.overlays) == 0 {
		return nil
	}
	return m.overlays[len(m.overlays)-1]
}

// natLog is one line of the log panel.
type natLog struct {
	at    time.Time
	text  string
	lv    int  // 0 = info, 1 = warning, 2 = error
	core  bool // came from the mihomo core, not the client itself
	stage bool // connection pipeline progress: the "sessions" view's material
}

func newNatModel() *natModel {
	return &natModel{
		proto:      protoWG,
		outerProto: protoWG,
		innerProto: protoWG,
		samples:    make([]int64, 0, 240),
		page:       pageHome,
		nodeFilter: "all",
		nodeSort:   "latency",
		logTab:     "run",
		set:        defaultSettings(),
	}
}

// ---------------------------------------------------------------------------
// UI + spot hit-testing
// ---------------------------------------------------------------------------

type spot struct {
	id      string
	r       walk.Rectangle
	enabled bool
}

type natUI struct {
	mw *walk.MainWindow
	cw *walk.CustomWidget

	m *natModel

	// lastHealAt paces the periodic stale-proxy sweep: the startup heal can be
	// skipped while an orphan core still holds the port, and the orphan dies
	// seconds later, so one check at launch is not enough.
	lastHealAt time.Time

	f  fonts
	sp []spot
	k  float64

	// The layout is adaptive: k is the display's DPI factor (times a shrink
	// factor on short non-home pages), ox/oy stay zero, and dw/dh are the
	// logical client width/height the breakpoints lay out against. dh excludes
	// the caption band. winW is the DPI-only logical width (no page shrink), so
	// the sidebar breakpoint does not drift when a short page is scaled down.
	ox, oy int
	dw, dh float64
	winW   float64
	// surfaceW/surfaceH are the painted surface's size in DEVICE pixels,
	// recorded by paint. The rail and its version line hang off the real
	// surface, not off the form's client rectangle (which is briefly shorter
	// right after the caption strip is applied). The offscreen renderer sets
	// them before painting, because it has no form to ask.
	surfaceW int
	surfaceH int
	// forceDPI pins the paint DPI for the offscreen renderer; zero means "ask
	// the canvas", which is what a real window does.
	forceDPI int
	// nodesHeadLeft is where the node page's head tools may start drawing: the
	// title and the mode switch end here. The tool group is laid out right to
	// left and stops at this edge, so a narrow window drops a tool rather than
	// painting it over the switch. It is published by paintPageHead each frame.
	nodesHeadLeft float64
	// fonts is the ramp's construction table, and fontK the scale it was built
	// for: paint rebuilds the whole ramp when the window scale drifts.
	fonts []fontSpec
	fontK float64

	glowSpr map[string]*glowSprite

	// scrimSpr caches the 2x2 premultiplied tile the modal scrim is stretched
	// from. Kept separate from glowSpr because glow tiles are keyed by size and
	// falloff while the scrim only ever varies by colour.
	scrimSpr map[uint32]*scrimSprite

	ctx    context.Context
	cancel context.CancelFunc

	// repairing keeps only one repair inside this process. Ownership keeps
	// other processes out, but nothing stops this loop from meeting the fail
	// count again while the goroutine it already spawned is still verifying a
	// candidate - and two repairs at once means two sets of core kills,
	// state writes and proxy changes interleaved on one session.
	repairing atomic.Bool

	// controlChecking serialises the remote-control check: the periodic loop
	// and the About page's button can fire at the same moment, and two checks
	// racing on one cached verdict would let the slower (stale) answer win.
	controlChecking atomic.Bool

	// rescanBusy keeps a burst of clicks on the refresh button (or a click
	// landing while the frame is redrawn) from starting several 1-2 minute
	// scans at once. Each one re-registers, rewrites the endpoint cache and
	// logs "重新扫描 WARP 端点" — four identical lines in one second were
	// four concurrent scans, not one.
	rescanBusy atomic.Bool

	// subDelayBusy keeps only one subscription latency test in flight; each
	// one starts its own temporary mihomo core.
	subDelayBusy atomic.Bool
	// subRefreshBusy keeps only one subscription re-fetch in flight: the
	// refresh button re-downloads every remembered URL.
	subRefreshBusy atomic.Bool

	// Frame cost. spinLoop drives the connect button at 60fps while a session
	// is in flight, so a frame that costs more than ~16ms cannot keep up: the
	// paint messages back up, the click that started it queues behind them, and
	// Windows paints the window as "not responding" — the busy cursor reported
	// as "点连接/断开时鼠标一直转圈". Measured from the outside, because the
	// alternative is guessing which of a dozen calls is the slow one.
	frameMu     sync.Mutex
	frameN      int64
	frameSum    time.Duration
	frameMax    time.Duration
	frameSlow   int64
	frameLogged time.Time
	// Section totals for the diag breakdown: wallpaper blit vs page body.
	spanT        map[string]time.Duration
	spanN        int64
	spanFrames   int64
	spanLogged   time.Time
	measureMu    sync.Mutex
	measureCache map[measureKey]int
	// uiStallThreshold is the round-trip delay past which a stall is logged.
	uiStallThreshold time.Duration

	// brushCache holds one solid brush per colour for the paint path. Creating
	// a brush is a GDI round trip, and the wallpaper alone asks for ~290 per
	// frame (four wave bands × 73 strips) plus ~70 ellipses; at 60fps while a
	// connect is in flight that was ~17,000 creations a second. Measured at
	// 27–42ms per frame against a 16ms budget, which is why the connect button
	// could not animate without the window going unresponsive.
	//
	// The palette is small and changes only with the theme, so the handles are
	// reused across frames and released by disposeBrushes. Animated tints add a
	// new colour every frame, so the map is generation-swept by sweepBrushes
	// instead of growing without bound.
	brushCache map[walk.Color]brushEntry
	brushGen   uint32
	penCache   map[walk.Color]penEntry
	penWCache  map[penWKey]penWEntry
	// wallBmp is the painted background, kept as a device bitmap: it depends on
	// the window size and the theme and on nothing else, so repainting it every
	// frame was pure waste.
	wallBmp *walk.Bitmap
	wallCV  *walk.Canvas
	wallW   int
	wallH   int
	wallSig string
	// mapBmp is the node map's dot-matrix land, cached for the same reason: the
	// point-in-polygon scan is ~5000 grid samples against twelve land masses, far
	// more than one frame's budget. It is keyed by pixel size alone (the land
	// colour is part of the bitmap), and disposeMap drops it on a theme change.
	mapBmp *walk.Bitmap
	mapCV  *walk.Canvas
	mapW   int
	mapH   int
	// mapSig is the bitmap's identity: pixel size, both palette colours and the
	// projection window. Keyed on size alone the map kept the previous theme's
	// (white) background after a dark/light switch — the bitmap is never
	// rebuilt unless something in this string changes.
	mapSig string
	// The cached bitmap covers mapSpanLon/Lat degrees starting at
	// mapShownLon0/mapShownLat1. A pure pan can be copied with a pixel offset;
	// a different span (zoom, resize) needs a rebuild.
	mapShownLon0, mapShownLat1 float64
	mapSpanLon, mapSpanLat     float64
	// ovLogo is the modal header's app mark, decoded and scaled once. A modals
	// repaint every time the caret blinks, so re-decoding the PNG per frame is
	// exactly the kind of per-frame work the frame budget cannot afford.
	ovLogo *walk.Bitmap
	// probeCarrier is the WARP base the OpenVPN probe dials through, prepared
	// once per run and cleared when it ends. Written before the probe workers
	// start, read by them, never touched by the painter.
	probeCarrier *probeCarrier

	// ni is the tray icon. Closing the window hides it there instead of
	// quitting, so the tunnel keeps running; the close is only allowed once
	// u.quitting is set from the tray menu.
	ni            *walk.NotifyIcon
	quitting      bool
	quitScheduled bool
	trayHinted    bool
	trayAttempts  int
	trayFailed    bool

	// scrollDrag is the settings scrollbar's grab state: the wheel used to be
	// the only way to scroll that page, which is what users complained about.
	scrollDrag   bool
	scrollGrabDY float64 // pointer offset inside the thumb, design units

	// logDrag is the run-log scrollbar's grab state, same contract as the
	// settings one: the thumb must be draggable, not wheel-only.
	logDrag   bool
	logGrabDY float64

	// pageAnimAt stamps a page switch so paintShell can slide/fade the new page
	// in; spinLoop keeps repainting until the transition window closes.
	pageAnimAt time.Time
	// ax/ay are the transient page-transition offset, in device pixels, added
	// into sx/sy (and removed in ux/uy). Zero except mid-transition.
	ax, ay int

	// connectCancel stops the connect pipeline started by connectAsync. The
	// button stays clickable while connecting, and that click has to do
	// something rather than being swallowed.
	connectCancel context.CancelFunc

	// stateEpoch invalidates a status-loop tick that loaded state before a
	// connect/disconnect/repair finished. Without it, an idle tick that was
	// already probing the local network when a connect completed applied the
	// stale connected:false snapshot last, and the freshly connected home page
	// flipped back to the LAN IP and local flag until the next tick.
	stateEpoch atomic.Int64

	// geomFrames/geomLastH drive the first-frame geometry trace: the bottom band
	// only exists while the surface is shorter than the widget, and these two
	// fields make the client log that difference itself.
	geomFrames int
	geomLastH  int

	// classBrush is the HBRUSH currently installed as the window class's
	// background (a raw GDI handle: walk does not expose brush handles). The
	// class owns it; this field exists so a palette change can release the old
	// one instead of leaking a handle per theme switch.
	classBrush uintptr
}

// s scales a length (width, height, radius) from the design grid to pixels.
func (u *natUI) s(v float64) int { return int(v*u.k + 0.5) }

// sx / sy scale a coordinate and add the centring offset; only these two may be
// used for an x or a y. Lengths go through s. sy also skips the caption band, so
// every page can keep using 0 as its own top edge while the window draws its
// buttons above it.
func (u *natUI) sx(v float64) int { return u.ox + u.ax + u.s(v) }
func (u *natUI) sy(v float64) int { return u.oy + u.ay + u.s(v+capH) }

// ux / uy are the inverse, for the few places that reason about a point the
// canvas already drew (the sparkline column fill).
func (u *natUI) ux(px int) float64 { return (float64(px) - float64(u.ox+u.ax)) / u.k }
func (u *natUI) uy(px int) float64 { return (float64(px) - float64(u.oy+u.ay)) / u.k }

func (u *natUI) r(x, y, w, h float64) walk.Rectangle {
	return walk.Rectangle{X: u.sx(x), Y: u.sy(y), Width: u.s(w), Height: u.s(h)}
}

func (u *natUI) p(x, y float64) walk.Point { return walk.Point{X: u.sx(x), Y: u.sy(y)} }

// pxRect is a rectangle given entirely in device pixels: full-bleed surfaces
// (the window, the sidebar strip) are not part of the design grid.
func pxRect(x, y, w, h int) walk.Rectangle {
	return walk.Rectangle{X: x, Y: y, Width: w, Height: h}
}

func (u *natUI) addSpot(id string, r walk.Rectangle, enabled bool) {
	u.sp = append(u.sp, spot{id: id, r: r, enabled: enabled})
}

// ---------------------------------------------------------------------------
// Entry point
// ---------------------------------------------------------------------------

func runNativeGUI(ctx context.Context, _ options) error {
	redirectLogs()
	// Restore a device identity left behind in a previous version's folder
	// before anything reads it. Logging the source matters: a user who "never
	// registered on this copy" needs to see that the account was carried over,
	// and a user who really lost it needs to see that it was not.
	if p, err := accountPath(); err == nil {
		if src := adoptAccount(p); src != "" {
			log.Printf("account: adopted %s -> %s", src, p)
		}
	}
	logStartupDiagnostics()
	enableDPIAwareness()
	// Closing the window only hides it, so a second double-click would start a
	// second client that fights this one for the mixed port and adds a second
	// tray icon. One instance per desktop; a repeat launch just raises the
	// existing window.
	if !claimSingleInstance() {
		return nil
	}
	// We are the only instance, so a resolver guard record on disk belongs to a
	// session that died without cleaning up. Put the adapters back before the
	// user notices DNS behaving strangely. A second instance must not do this:
	// it would undo the running session's guard on its way out.
	restoreHostDNS()
	// Same reasoning for the wintun adapters a crashed TUN session left behind.
	// newTunDeviceName() mints a fresh name per connect to dodge the phantom
	// device node such a crash leaves in the registry, which also means nothing
	// ever opens the abandoned adapter again — they accumulate forever as
	// 本地连接 N. Sweep them at startup, where we are the only instance and no
	// session can be holding one open. Elevation-gated: pnputil needs it, and a
	// non-elevated run must not try (it would just log a failure per device).
	go reapStaleWintun()

	mw, err := walk.NewMainWindow()
	if err != nil {
		return fmt.Errorf("create window: %w", err)
	}
	if tb := mw.ToolBar(); tb != nil {
		tb.SetVisible(false)
	}
	// walk creates a status bar that nobody asked for. It is part of the client
	// area, and once the caption is stripped it turns into a grey strip under the
	// page that also pushes the window past the work area. The client is the
	// 1080x734 design grid and nothing else.
	if sb := mw.StatusBar(); sb != nil {
		sb.SetVisible(false)
	}
	mw.SetTitle("XEHN VPN Client")
	// Design units are 96-DPI logical pixels, so the initial client is scaled by
	// the display DPI: on a 200% screen the same window would otherwise open at
	// half its intended apparent size with tiny text. fitDesignWindow caps and
	// centres it once the window knows its monitor.
	dpi := windowDPI(uintptr(mw.Handle()))
	if err := mw.SetClientSizePixels(walk.Size{
		Width:  int(math.Round(defaultW * dpi / 96)),
		Height: int(math.Round(defaultH * dpi / 96)),
	}); err != nil {
		mw.Dispose()
		return fmt.Errorf("set client size: %w", err)
	}
	// The pages are adaptive, so the floor is the smallest layout they support
	// rather than a scaled copy of one fixed grid. WM_GETMINMAXINFO enforces the
	// same floor in physical pixels during a drag.
	mw.SetMinMaxSizePixels(walk.Size{
		Width:  int(math.Round(minW * dpi / 96)),
		Height: int(math.Round(minH * dpi / 96)),
	}, walk.Size{})

	u := &natUI{
		mw:  mw,
		m:   newNatModel(),
		sp:  make([]spot, 0, 128),
		ctx: ctx,
	}

	// Preferences first, so the window opens with the theme and language the
	// user chose last time. Autostart is read back from the registry rather
	// than trusted from the file: the registry is what actually launches the
	// program, and a value removed by hand must not keep showing as "on".
	// A leftover .new means an earlier update never finished; a leftover .old
	// means it did and this is the new binary. Either way, clear them.
	if exe, eerr := os.Executable(); eerr == nil {
		cleanupUpdateLeftovers(exe)
	}

	u.m.set = loadSettings()
	// A previous session that was killed from Task Manager (or crashed) never
	// got to put WinINET back, and the browser then stays pointed at a port
	// nobody listens on — the reported "no internet after quitting". Heal it
	// before anything else can rely on the proxy state.
	u.healStaleProxy()
	u.m.set.AutoStart = autoStartEnabled()
	u.syncSessionFromSettings()

	// Every install carries a control code from its first run: it is what the
	// published stop list matches against, so it has to exist before the first
	// check. Minting it here (not in the settings page) means a client that
	// never opens Settings still reports an identity.
	if u.m.set.ensureControlCode() {
		if err := saveSettings(u.m.set); err != nil {
			u.addLog(tr("设置保存失败: ")+err.Error(), true)
		}
	}
	// The cached verdict is applied before any network call: a client stopped
	// last run stays stopped even when this run starts offline.
	u.m.control = loadControlState()
	u.m.control.Code = u.m.set.ControlCode
	u.applyTheme()
	u.applyLang()

	// Sizes are Windows POINTS, and the mock is authored at 1440x900 CSS pixels:
	// one mock pixel is 0.75 design px on this 1080-wide grid, and one design px
	// is 0.75pt. So pt = mockPx * 0.5625 — reading the mock's pixel sizes
	// straight into the ladder is what made every label a third too large. The
	// floor is 7pt: below that Chinese glyphs turn to mush even though the mock
	// asks for it.
	u.fonts = defaultFontSpecs(u)
	if err := u.rebuildFonts(1); err != nil {
		mw.Dispose()
		return err
	}

	cw, err := walk.NewCustomWidgetPixels(mw, 0, u.paint)
	if err != nil {
		mw.Dispose()
		return err
	}
	cw.SetPaintMode(walk.PaintBuffered)
	cw.SetBoundsPixels(mw.ClientBoundsPixels())
	u.cw = cw

	// The custom widget is the form's only child and must fill it. Without a
	// layout, FormBase.startLayout() (run when the window becomes visible)
	// dereferences a nil layout; a zero-margin VBox stretches the greedy
	// custom widget across the whole client area.
	layout := walk.NewVBoxLayout()
	_ = layout.SetMargins(walk.Margins{})
	_ = layout.SetSpacing(0)
	if err := mw.SetLayout(layout); err != nil {
		mw.Dispose()
		return fmt.Errorf("set layout: %w", err)
	}

	u.ctx, u.cancel = context.WithCancel(ctx)

	mw.SizeChanged().Attach(func() {
		b := mw.ClientBoundsPixels()
		u.syncSurfaceHost(b.Width, b.Height, false)
		cw.Invalidate()
	})

	cw.MouseDown().Attach(func(x, y int, _ walk.MouseButton) { u.onDown(x, y) })
	cw.MouseMove().Attach(func(x, y int, b walk.MouseButton) { u.onMove(x, y, b) })
	cw.MouseWheel().Attach(func(x, y int, b walk.MouseButton) { u.onWheel(x, y, b) })
	// Keyboard. The window draws its own text field, so it needs both streams:
	// KeyDown for the virtual keys (Esc / Enter / Backspace) and WM_CHAR for the
	// composed characters. Without the second one the port dialog could be
	// opened but never typed into — which is exactly how it behaved.
	cw.KeyDown().Attach(func(k walk.Key) { u.onKey(k) })
	cw.SetCharFunc(func(r rune) { u.onChar(r) })

	go u.statusLoop()
	go u.shareLoop()
	go u.spinLoop()
	go u.caretLoop()
	go u.guardLogLoop()
	go u.probeCore()          // stats the core, asks it which protocols it can parse
	go u.startGeoAutoUpdate() // periodic ruleset refresh, silent unless it changes
	u.reloadEndpoints(false)  // fast cache read on the (main) GUI goroutine
	// Pool refresh and latency tests are MANUAL ONLY now. Startup only reads an
	// already cached list: no network fetch, no TCP probe, no classification.
	u.loadVPNGateCacheOnly()

	// Closing the window parks it in the tray instead of quitting: the session
	// keeps running, which is what a VPN client has to do. Only the tray menu's
	// "exit" sets u.quitting and lets the close through — unless the user turned
	// 关闭时最小化到托盘 off, in which case X really means quit.
	mw.Closing().Attach(func(canceled *bool, _ walk.CloseReason) {
		if u.quitting {
			return
		}
		if u.ni == nil || u.trayFailed {
			// Without a tray icon there is no way back to a hidden window, so
			// closing has to mean closing.
			u.quitting = true
			return
		}
		if !u.m.set.CloseToTray {
			u.quitting = true
			return
		}
		*canceled = true
		mw.Hide()
		if !u.trayHinted {
			u.trayHinted = true
			u.trayHint()
		}
	})

	// Place the window BEFORE it is ever painted.
	//
	// This used to run after mw.Show(), which is what the startup flicker was:
	// the window appeared at walk's default size and position WITH a caption
	// bar, and then three visible mutations followed in a row — strip the
	// caption, resize to the design grid, move to the work-area centre. Each
	// one repainted, so the user saw a window that jumped size, jumped
	// position, and lost its title bar.
	//
	// Doing the geometry first means Show() is the only time the window becomes
	// visible, and it is already the right size in the right place. The caption
	// strip stays after Show on purpose: walk applies its own window styles when
	// the form is shown, so removing WS_CAPTION earlier would be undone.
	u.fitDesignWindow()
	u.constrainWindowToWorkArea()

	mw.Show()
	u.initTray()
	u.stripCaptionBar()
	u.setWindowIcon()
	// Show() runs BEFORE the caption strip, because walk re-applies its window
	// styles on Show and would undo an earlier strip. The first visible frame is
	// therefore painted while the window still has a title bar: the client area
	// is 34px shorter than final, so the bottom of the window is unpainted and
	// shows the window class's white brush — the "启动时底部白边，过一会儿才消失"
	// report. Both themes showed it, because the leak is the class background,
	// not either palette.
	//
	// Fix: after stripping, re-fit the widget and force ONE synchronous repaint
	// before the message loop starts. The repaint used to be deferred to the
	// next idle message, which is exactly the window the user could see.
	u.syncSurfaceToClient()
	u.cw.Invalidate()
	u.paintNow()
	u.invalidate()

	// The licence reminder comes first: it is a condition of using this build,
	// and it must not be buried under an auto-connect pipeline or a scan.
	u.showStartupNotice()
	if u.m.control.Stopped {
		u.controlStoppedDialog()
	}
	// Check once now (the cached verdict may be hours old), then keep checking
	// for as long as the window lives.
	u.startControlCheck(false)
	go u.controlLoop()
	// Watch the thread the user actually feels. Both probes are passive: the
	// frame counter rides on paint, the round-trip probe waits from another
	// goroutine. Nothing is logged until something is actually slow.
	u.startUIStallProbe()
	u.startAutoClick()

	// Auto-connect starts here, after the window exists: the connect pipeline
	// posts its progress through Synchronize, which is a PostMessage and simply
	// waits in the queue until Run drains it below.
	if u.m.set.AutoConnect {
		u.addLog(tr("设置：启动后自动连接"), false)
		u.doConnect()
	}

	_ = mw.Run()

	// Stop the workers before tearing anything down, so no goroutine posts into
	// a disposed window.
	if u.cancel != nil {
		u.cancel()
	}
	// The message loop has ended, so nothing can paint any more: this is the
	// only point where the cached GDI objects are provably unreferenced. They
	// are ours, not walk's, so nothing else will free them.
	u.disposeWallpaper()
	u.disposeBrushes()
	// The session choices (protocol, TUN, Psiphon, autostart) are part of the
	// preference file too, so closing the window is the last chance to record
	// them for the next run.
	u.persistSession()
	// Drop the single-instance claim BEFORE the slow cleanup below. A successor
	// started by relaunchElevated is waiting on exactly this mutex; the cleanup
	// can take the full 10s timeout, and holding the claim through it is what
	// made every elevation handoff look like "already running" and exit.
	releaseSingleInstance()
	// State on disk is the source of truth (the UI flag can lag a connect
	// that just finished), so always run the disconnect cleanup: the system
	// proxy must never outlive the window, and the elevated daemon (when in
	// use) makes the restore silent. Safe on an already-disconnected machine.
	// Bounded: a wedged core kill, or a proxy restore that falls back to the
	// elevated helper and waits on a UAC prompt, must not keep a windowless
	// process alive in Task Manager.
	done := make(chan struct{})
	go func() {
		_ = runDisconnectCmd(context.Background(), options{mixedPort: core.DefaultMixedPort})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
	}
	// Last line of defence, and it runs on both paths. runDisconnectCmd restores
	// the snapshot, but that call can wedge (elevation prompt nobody answered,
	// security software swallowing the write) and the state file can be missing
	// entirely. A host proxy pointing at a port whose core just died is the
	// single worst outcome of this program: the user closes it and every page
	// times out until they find Windows' proxy settings. Clearing is idempotent
	// and only touches the proxy when it names our port.
	clearProxyIfOurs(u.m.set.MixedPort, core.DefaultMixedPort)
	// Same last line of defence for the resolver half, and it is the one that
	// bites hardest: the adapters are machine-wide, so a guard left behind
	// breaks every program on the box, not just the browser. The disconnect
	// above restores it on its normal path, but that path is exactly what the
	// 10s timeout just abandoned — a wedged UAC prompt or a hung core kill
	// skips it entirely, and this call is idempotent when it already ran.
	restoreHostDNS()
	// And the tunnel's own adapter: closing a wintun handle leaves the device
	// installed (measured — Status=Disconnected, still listed in Network
	// Connections), so a session that ends normally would still leave one
	// behind. This is the first moment no tunnel can hold it open, which is
	// why it belongs here and not earlier.
	go reapOwnTunAdapters()
	// And the cores themselves. runDisconnectCmd kills the recorded pid plus a
	// sweep, but it runs under the 10s timeout above and that timeout is exactly
	// what a wedged core kill hits. A dozen leftover mihomo processes is what
	// the user sees in Task Manager after closing the window, and each one still
	// holds its ports and its wintun handle — the "environment not cleaned up"
	// report. KillStaleCores matches the image path, so it cannot touch another
	// program's core.
	if cDir, cerr := coreDir(); cerr == nil {
		if n := core.KillStaleCores(core.CoreInDir(cDir)); n > 0 {
			u.addLog(trf("已清理 %d 个残留核心进程", n), false)
		}
	}
	// Hand health ownership back: this window's claim must not outlive it, or
	// every other process would keep standing aside for an owner that left.
	releaseHealthOwner(os.Getpid())
	u.disposeFonts()
	u.freeGlowSprites()
	disposeLogo()
	cw.Dispose()
	mw.Dispose()
	return nil
}

// healStaleProxy clears a WinINET proxy that still points at our mixed port
// while nothing is listening on it. It is the startup half of the cleanup: the
// exit path restores the proxy, and this catches the sessions that never reached
// it (killed, crashed, or a restore that was blocked).
// healProxyIfStale clears a host proxy that points at our port while nothing is
// listening on it. Safe to call off the GUI thread; returns true when it
// actually cleared something, so the caller can log it once.
func healProxyIfStale(port int) bool {
	if port <= 0 {
		port = core.DefaultMixedPort
	}
	if !core.SystemProxyEnabledAt(port) {
		return false
	}
	if conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 200*time.Millisecond); err == nil {
		_ = conn.Close()
		return false
	}
	return core.ClearSystemProxy() == nil
}

func (u *natUI) healStaleProxy() {
	port := u.m.set.MixedPort
	if port <= 0 {
		port = core.DefaultMixedPort
	}
	if !core.SystemProxyEnabledAt(port) {
		return
	}
	// A core left behind by a killed session still holds the port, so the
	// liveness probe below would see a listener and keep a proxy that is about
	// to die with the orphan. Sweep the orphans first — that is exactly the
	// sequence behind "I closed it, reopened it, still no internet": the stale
	// core answered the probe, the heal was skipped, then the watchdog killed
	// the core and the proxy was left pointing at nothing.
	if cDir, err := coreDir(); err == nil {
		_ = core.KillStaleCores(core.CoreInDir(cDir))
	}
	// Only stale when nothing answers: a second instance or a live core would
	// own this port, and clearing then would break a working session.
	if !healProxyIfStale(port) {
		return
	}
	u.addLog(trf("已清理上次退出残留的系统代理（127.0.0.1:%d）", port), false)
}

func (u *natUI) disposeFonts() {
	for _, spec := range u.fonts {
		if f := *spec.dst; f != nil {
			f.Dispose()
			*spec.dst = nil
		}
	}
}

// rebuildFonts recreates the whole type ramp at the given zoom: every face is
// its design size times zoom, so at 1.5x the text is 1.5x too and the layout
// keeps the proportions it was designed with. Painted text is the only part of
// this window that is not scaled by the geometry helpers, and without this the
// cards grow while the words inside them stay 9pt.
//
// zoom is not u.k: k also contains the display's DPI (a 200% screen gives
// k = 2 for the default window), and GDI already renders a point size at that
// DPI. Dividing it out leaves the pure "the user made the window bigger"
// factor — the one thing the fonts have to follow.
//
// It is called from paint (the GUI thread) and only when the scale actually
// moved, so a drag-resize rebuilds at most a few dozen times.
func (u *natUI) rebuildFonts(zoom float64) error {
	if zoom <= 0 {
		zoom = 1
	}
	// Refresh the SPECS first. defaultFontSpecs bakes in the 界面字号 rung
	// (small/medium/large), so a cached slice keeps the point sizes from
	// whenever it was built — which is why changing the setting did nothing
	// until the next start. Rebuilding them here makes the change take effect on
	// the next frame, without a cache key to keep in sync.
	if u.m != nil {
		u.disposeFonts()
		u.fonts = defaultFontSpecs(u)
	}
	u.fontK = zoom
	for _, spec := range u.fonts {
		// The floor must stay low: at 200% DPI a 1:1 window needs zoom 0.5,
		// where a 6pt clamp would inflate every small face by a third.
		pt := int(math.Round(float64(spec.pt) * zoom))
		if pt < 3 {
			pt = 3
		}
		f, err := walk.NewFont(spec.name, pt, spec.style)
		if err != nil && spec.name != uiFontFallback {
			// The UI variant is missing on very old installs: fall back once.
			f, err = walk.NewFont(uiFontFallback, pt, spec.style)
		}
		if err != nil {
			return fmt.Errorf("font: %w", err)
		}
		if old := *spec.dst; old != nil {
			old.Dispose()
		}
		*spec.dst = f
	}
	return nil
}

// scaleFonts keeps the ramp in step with the window: a one-percent change is
// invisible, so it is not worth recreating eighteen faces for it.
func (u *natUI) scaleFonts(zoom float64) {
	if u.fontK > 0 && math.Abs(zoom-u.fontK) < 0.02 {
		return
	}
	if err := u.rebuildFonts(zoom); err != nil {
		u.fontK = zoom // do not retry every frame
	}
}

// syncPanics counts recovered callback panics so a broken worker reports once
// instead of flooding the panel.
var syncPanics int

func (u *natUI) sync(f func()) {
	if u.cw == nil {
		return
	}
	u.mw.Synchronize(func() {
		// A worker hands its result back through here. A panic inside the
		// callback would otherwise unwind the message loop and take the whole
		// process with it — the "it just closed by itself" report. Recover, log
		// once, and keep the session alive: whatever the callback failed to
		// apply is one stale value, not a lost connection.
		defer func() {
			if rec := recover(); rec != nil {
				syncPanics++
				if syncPanics <= 5 {
					u.appendLog(fmt.Sprintf("后台回调异常（已跳过该次更新）: %v", rec), 2, false, false)
					u.invalidate()
				}
			}
		}()
		f()
	})
}

func (u *natUI) invalidate() {
	if u.cw != nil {
		_ = u.cw.Invalidate()
	}
}

// invalidateRect marks one region dirty. Used by the animation loop: a frame
// clipped to the animated box costs a fraction of a full one, so the message
// queue stays short enough that a click is picked up on the next frame.
// Reports whether the region was accepted.
func (u *natUI) invalidateRect(r walk.Rectangle) bool {
	// The dirty rectangle must go to the WIDGET, not the form: every pixel is
	// painted by the custom widget's WM_PAINT, so invalidating the form only
	// makes the form erase itself with its own background brush and hand a
	// black (dark theme) or white (light theme) rectangle to the screen until
	// the next full frame — the "点击时闪黑框" report.
	if u.cw == nil || r.Width <= 0 || r.Height <= 0 {
		return false
	}
	rc := win.RECT{
		Left:   int32(r.X),
		Top:    int32(r.Y),
		Right:  int32(r.X + r.Width),
		Bottom: int32(r.Y + r.Height),
	}
	return win.InvalidateRect(u.cw.Handle(), &rc, false)
}

// paintSlowFrame is the budget one frame has before the animation loop stops
// keeping up. 16ms is the 60fps tick; anything near it means every tick is
// spending its whole interval drawing and user input waits for a gap.
const paintSlowFrame = 16 * time.Millisecond

// diagLogf writes a probe line. When XEHN_DIAG_FILE is set the line goes to
// that file instead of stderr: a GUI build launched by double-click has no
// console to read, and redirectLogs() may have moved stderr into xehn.log
// where it is buried under the core's chatter. The probes exist to be measured
// on a real machine, so they need a sink that is always readable.
var diagFile = os.Getenv("XEHN_DIAG_FILE")

func diagLogf(format string, args ...any) {
	if diagFile != "" {
		if f, err := os.OpenFile(diagFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
			fmt.Fprintf(f, format+"\n", args...)
			_ = f.Close()
			return
		}
	}
	log.Printf(format, args...)
}

// span accumulates one named paint section so the breakdown names the part that
// actually costs, instead of the whole frame being one opaque number. Diag mode
// only; a shipped frame does nothing but read a global string.
//
// Each entry's total is divided by the frame count, not by the number of span
// calls: a frame makes a dozen calls, so dividing by calls under-reports every
// section by that factor (it read as 1.4ms for a frame that was really 15ms).
func (u *natUI) span(name string, start time.Time) {
	if diagFile == "" {
		return
	}
	u.frameMu.Lock()
	if u.spanT == nil {
		u.spanT = map[string]time.Duration{}
	}
	u.spanT[name] += time.Since(start)
	u.spanN++
	var out string
	if time.Since(u.spanLogged) >= 5*time.Second && u.spanFrames > 0 {
		u.spanLogged = time.Now()
		names := make([]string, 0, len(u.spanT))
		for k := range u.spanT {
			names = append(names, k)
		}
		sort.Strings(names)
		var sb strings.Builder
		for _, k := range names {
			fmt.Fprintf(&sb, "%s=%v ", k, (u.spanT[k] / time.Duration(u.spanFrames)).Round(100*time.Microsecond))
		}
		out = fmt.Sprintf("分项（近 %d 帧平均）：%s", u.spanFrames, sb.String())
		u.spanT = map[string]time.Duration{}
		u.spanN, u.spanFrames = 0, 0
	}
	u.frameMu.Unlock()
	if out != "" {
		diagLogf("[ui] %s", out)
	}
}

// beginSpanFrame marks one painted frame for the span averages.
func (u *natUI) beginSpanFrame() {
	if diagFile == "" {
		return
	}
	u.frameMu.Lock()
	u.spanFrames++
	u.frameMu.Unlock()
}

// recordFrame folds one frame's cost into the rolling counters and logs a line
// when a slow frame happens — at most one line per five seconds, because the
// point is to name the problem, not to become one.
func (u *natUI) recordFrame(d time.Duration) {
	u.frameMu.Lock()
	u.frameN++
	u.frameSum += d
	if d > u.frameMax {
		u.frameMax = d
	}
	if d >= paintSlowFrame {
		u.frameSlow++
	}
	var report string
	// In diag mode the line is emitted even for a fast frame, otherwise a run
	// that went well leaves an empty file and reads exactly like a run that
	// never started.
	if d >= paintSlowFrame || os.Getenv("XEHN_DIAG_FILE") != "" {
		if now := time.Now(); now.Sub(u.frameLogged) >= 5*time.Second {
			u.frameLogged = now
			avg := time.Duration(0)
			if u.frameN > 0 {
				avg = u.frameSum / time.Duration(u.frameN)
			}
			report = fmt.Sprintf("单帧绘制 %v（预算 %v），近 %d 帧中 %d 帧超预算，平均 %v，最长 %v；页面=%s 忙碌=%v",
				d.Round(time.Millisecond), paintSlowFrame, u.frameN, u.frameSlow,
				avg.Round(time.Millisecond), u.frameMax.Round(time.Millisecond), u.m.page, u.m.working)
		}
	}
	u.frameMu.Unlock()
	if report != "" {
		diagLogf("[ui] %s", report)
	}
	// Geometry trace: the first frames are the only place the band can exist,
	// and its height is the difference between two of these numbers.
	if u.geomFrames < 12 || u.surfaceH != u.geomLastH {
		u.geomFrames++
		u.geomLastH = u.surfaceH
		u.diagGeometry(fmt.Sprintf("paint#%d", u.geomFrames))
	}
}

// frameStats returns the rolling frame counters for the diagnostics page.
func (u *natUI) frameStats() (n, slow int64, avg, max time.Duration) {
	u.frameMu.Lock()
	defer u.frameMu.Unlock()
	if u.frameN > 0 {
		avg = u.frameSum / time.Duration(u.frameN)
	}
	return u.frameN, u.frameSlow, avg, u.frameMax
}

// startAutoClick is the harness hook for reproducing a click with nobody at the
// mouse. XEHN_UI_AUTOCLICK is a comma separated list of "<spot-id>@<ms>"; each
// entry fires once, that many milliseconds after the window opens, through the
// same action() the mouse handler calls. The symptom under investigation only
// appears while a connect runs, so it has to be reproducible from a script —
// and env-gated, so a shipped build can never click itself.
func (u *natUI) startAutoClick() {
	spec := os.Getenv("XEHN_UI_AUTOCLICK")
	if spec == "" {
		return
	}
	for _, item := range strings.Split(spec, ",") {
		name, msStr, ok := strings.Cut(strings.TrimSpace(item), "@")
		if !ok || name == "" {
			continue
		}
		ms, err := strconv.Atoi(msStr)
		if err != nil || ms < 0 {
			continue
		}
		time.AfterFunc(time.Duration(ms)*time.Millisecond, func() {
			select {
			case <-u.ctx.Done():
				return
			default:
			}
			diagLogf("[ui] 自动点击 %s", name)
			u.sync(func() {
				u.m.hover = name
				u.action(name)
				u.invalidate()
			})
		})
	}
}

// gdiObjects and userObjects report this process's live GDI and USER handle
// counts. A frame that leaks one handle per draw does not fail loudly — it just
// gets slower as the tables fill, which reads as "the window gets laggier the
// longer it stays open". Counting them is the only way to tell that apart from
// a genuinely expensive frame.
func gdiObjects() int {
	return guiResourceCount(0)
}

func userObjects() int {
	return guiResourceCount(1)
}

func guiResourceCount(kind uintptr) int {
	user32 := windows.NewLazySystemDLL("user32.dll")
	n, _, _ := user32.NewProc("GetGuiResources").Call(uintptr(windows.CurrentProcess()), kind)
	return int(n)
}

// startUIStallProbe measures the GUI thread's responsiveness from outside it.
//
// The probe is a blocking SendMessage(WM_NULL): it returns only once the thread
// has drained its queue far enough to call the window procedure, so the wait is
// exactly how long a user's click would have sat in the queue. walk's
// Synchronize cannot be used here — it is fire-and-forget (PostMessage plus a
// queue), so it returns immediately and measures nothing.
//
// This catches the case the frame counter cannot: a single synchronous call —
// a registry write, a file read, a netsh invocation — sitting on the UI thread.
// The probe runs on its own goroutine, so it never adds load to the thread it
// is watching.
func (u *natUI) startUIStallProbe() {
	if u.uiStallThreshold <= 0 {
		u.uiStallThreshold = 250 * time.Millisecond
	}
	if u.mw == nil {
		return
	}
	h := u.mw.Handle()
	go func() {
		t := time.NewTicker(250 * time.Millisecond)
		defer t.Stop()
		var lastLog, lastSum time.Time
		var maxD time.Duration
		var over int
		for {
			select {
			case <-u.ctx.Done():
				return
			case <-t.C:
			}
			start := time.Now()
			win.SendMessage(h, win.WM_NULL, 0, 0)
			d := time.Since(start)
			if d > maxD {
				maxD = d
			}
			// 80ms is four 60fps frames: past that a click visibly waits for the
			// thread, even though nothing has "hung" yet.
			if d >= 80*time.Millisecond {
				over++
			}
			if d >= u.uiStallThreshold && time.Since(lastLog) >= 2*time.Second {
				lastLog = time.Now()
				diagLogf("[ui] 界面线程响应延迟 %v（阈值 %v）：页面=%s 忙碌=%v 连接中=%v",
					d.Round(time.Millisecond), u.uiStallThreshold, u.m.page, u.m.working, u.m.connecting)
			}
			if diagFile != "" && time.Since(lastSum) >= 5*time.Second {
				lastSum = time.Now()
				diagLogf("[ui] 界面线程往返：近 5s 最大 %v，超过 80ms %d 次；GDI=%d USER=%d",
					maxD.Round(time.Millisecond), over, gdiObjects(), userObjects())
				maxD, over = 0, 0
			}
		}
	}()
}

// ---------------------------------------------------------------------------
// DPI + dark title bar (lazy DLL, no CGO)
// ---------------------------------------------------------------------------

func enableDPIAwareness() {
	user32 := windows.NewLazySystemDLL("user32.dll")
	proc := user32.NewProc("SetProcessDpiAwarenessContext")
	for _, c := range []uintptr{^uintptr(3), ^uintptr(2)} { // -4, -3
		if r, _, _ := proc.Call(c); r != 0 {
			return
		}
	}
	user32.NewProc("SetProcessDPIAware").Call()
}

// ---------------------------------------------------------------------------
// Workers
// ---------------------------------------------------------------------------

// controlLoop re-reads the published stop list while the window is open: a
// session running when its code gets stopped is torn down on the next tick,
// not on the next restart.
func (u *natUI) controlLoop() {
	t := time.NewTicker(controlCheckEvery)
	defer t.Stop()
	for {
		select {
		case <-u.ctx.Done():
			return
		case <-t.C:
			u.sync(func() { u.startControlCheck(false) })
		}
	}
}

// startControlCheck runs on the GUI thread: it touches the model, then hands
// the fetch to a worker that reports back through sync. manual is the About
// page's button — only a manual check reports an unreachable list, because a
// periodic one saying "still offline" every quarter hour is just noise.
func (u *natUI) startControlCheck(manual bool) {
	if !u.controlChecking.CompareAndSwap(false, true) {
		return
	}
	u.m.controlBusy = true
	u.invalidate()
	code := u.m.set.ControlCode
	prev := u.m.control
	go func() {
		st := evaluateControl(u.ctx, code, prev)
		u.sync(func() {
			u.controlChecking.Store(false)
			u.m.controlBusy = false
			wasStopped := u.m.control.Stopped
			u.m.control = st
			if err := saveControlState(st); err != nil {
				u.addLog(tr("远程控制状态保存失败")+": "+err.Error(), true)
			}
			switch {
			case st.Stopped && !wasStopped:
				u.addLog(tr("远程控制：本机控制码已被停用"), true)
				if u.m.connected && !u.m.working {
					u.doDisconnect()
				}
				u.controlStoppedDialog()
			case st.Stopped:
				// Already known: keep a live session down, but do not repeat
				// the dialog on every tick.
				if u.m.connected && !u.m.working {
					u.doDisconnect()
				}
				if manual {
					u.controlStoppedDialog()
				}
			case manual && !st.Reached:
				u.addLog(tr("远程控制：停用名单不可达（网络受限），沿用上次结果"), true)
			case manual:
				u.addLog(tr("远程控制：控制码正常"), false)
			}
			u.invalidate()
		})
	}()
}

// guardLogLoop mirrors the detached health guard's findings into the log panel.
// The guard is a separate process whose stderr lands in xehn.log, not in this
// window's in-memory log; without this mirror a guard-driven repair or give-up
// flips the home tile to "disconnected" with no explanation on screen (the
// "connected then disconnected, but the log says nothing" report). Only lines
// the guard tags with [guard] are surfaced, so the GUI's own file output and the
// core's chatter are not duplicated here.
func (u *natUI) guardLogLoop() {
	home, err := appDir()
	if err != nil {
		return
	}
	path := filepath.Join(home, "xehn.log")
	var offset int64
	if fi, serr := os.Stat(path); serr == nil {
		offset = fi.Size()
	}
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-u.ctx.Done():
			return
		case <-t.C:
		}
		f, oerr := os.Open(path)
		if oerr != nil {
			continue
		}
		fi, serr := f.Stat()
		if serr != nil {
			f.Close()
			continue
		}
		if fi.Size() < offset {
			offset = 0 // truncated or rotated
		}
		if fi.Size() == offset {
			f.Close()
			continue
		}
		if _, serr := f.Seek(offset, io.SeekStart); serr != nil {
			f.Close()
			continue
		}
		data, _ := io.ReadAll(io.LimitReader(f, 1<<20))
		f.Close()
		// Consume only complete lines so a line being appended concurrently is
		// not split across two ticks.
		end := strings.LastIndexByte(string(data), '\n')
		if end < 0 {
			continue
		}
		offset += int64(end + 1)
		var guardBatch []struct {
			msg string
			bad bool
		}
		for _, line := range strings.Split(string(data[:end+1]), "\n") {
			line = strings.TrimRight(line, "\r")
			i := strings.Index(line, "[guard]")
			if i < 0 {
				continue
			}
			txt := strings.TrimSpace(line[i+len("[guard]"):])
			if txt == "" {
				continue
			}
			bad := strings.Contains(txt, "失败") || strings.Contains(txt, "断开") ||
				strings.Contains(txt, "无法") || strings.Contains(txt, "结束会话")
			guardBatch = append(guardBatch, struct {
				msg string
				bad bool
			}{msg: "守护：" + txt, bad: bad})
		}
		if len(guardBatch) > 0 {
			u.sync(func() {
				for _, g := range guardBatch {
					u.addLog(g.msg, g.bad)
				}
				if u.m.page == pageLogs {
					u.invalidate()
				}
			})
		}
	}
}

// rateFromTotals turns two cumulative counter reads into a bytes/sec rate and
// updates the session totals. It returns -1 for either direction when no rate is
// knowable yet (first sample, or the counters went backwards because the core
// restarted them on a reconnect) — the caller only paints non-negative values.
//
// Why not the core's own per-event "up"/"down": /traffic emits one object per
// second whose fields are the delta of mihomo's last accounting window, not the
// throughput of the transfer in flight. Measured on a live session they ranged
// from 9.8 KB/s to 15 MB/s within a single download and read 0 in between, which
// is why the panel displayed a 12 MB/s session as "20-30 Mbps down / 120+ up".
// Differencing the cumulative counters tracked the same transfer to within 1%
// (14.08 vs 13.92 MB/s over one window).
func (m *natModel) rateFromTotals(upTotal, downTotal int64, now time.Time) (up, down int64) {
	prevUp, prevDown, prevAt := m.trafficUp, m.trafficDown, m.trafficAt
	m.trafficUp, m.trafficDown, m.trafficAt = upTotal, downTotal, now
	// stays -1,-1 when there is nothing to difference
	up, down = -1, -1
	if prevAt.IsZero() || upTotal < prevUp || downTotal < prevDown {
		return up, down
	}
	el := now.Sub(prevAt).Seconds()
	if el < 0.5 {
		return up, down
	}
	up = int64(float64(upTotal-prevUp) / el)
	down = int64(float64(downTotal-prevDown) / el)
	// The "本次会话" text claims these are the session's totals, which is what
	// the cumulative counters already are. They used to be left at 0 forever.
	m.sessionUp, m.sessionDown = upTotal, downTotal
	return up, down
}

func (u *natUI) statusLoop() {
	// A killed client, a crash or a reboot leaves connected:true plus the
	// PREVIOUS exit IP/country in state.json. The first tick would otherwise
	// paint that stale (often US) exit for seconds before the idle probe
	// corrects it — the "starts as America, then shows the local IP" report.
	// A live mihomo answers its local API instantly; if it does not, there is
	// no session to display. Do this once at startup, not on every tick.
	if st, err := loadState(); err == nil && st.Connected {
		if _, _, terr := core.Traffic(st.APIPort); terr != nil {
			st.Connected = false
			st.ExitIP, st.ExitIPv6, st.Country, st.Colo, st.NodeCity = "", "", "", "", ""
			st.CorePID, st.PsiphonPID = 0, 0
			_ = saveState(st)
		}
	}
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	var blocker string
	localTick := 0
	var lip, lcc, lcity string
	// Consecutive failed tunnel probes. An endpoint DPI tears down
	// mid-session leaves a Connected light over a dark tunnel — the exact
	// "shows connected but every page fails" state this client must never
	// show. Three misses in a row (≥6s, and each probe already waits 8s on
	// a hanging tunnel) is death; one slow answer must not trip it.
	tunnelFails := 0
	const tunnelFailLimit = 3
	for {
		select {
		case <-u.ctx.Done():
			return
		case <-t.C:
		}
		epoch := u.stateEpoch.Load()
		st, err := loadState()
		if err != nil {
			st = clientState{}
		}
		// The proxy-blocked banner names the usual suspect once, off the GUI
		// thread; the result outlives the loop variable.
		if st.ProxyWarn != "" && !u.m.blockerChecked {
			u.m.blockerChecked = true
			blocker = core.DetectProxyBlocker()
		}
		var exIP, exIPv6, cc, colo, city string
		var lat int64 = -1
		var up, down int64 = -1, -1
		if st.Connected {
			// Start from the persisted values and only override with fields the
			// probe actually returned: a CN egress gets 403/empty JSON from
			// speed.cloudflare.com/meta, and blanking the country/colo that the
			// connect itself verified makes them flicker off right after
			// "Connected" appears.
			exIP, exIPv6, cc, colo, city = st.ExitIP, st.ExitIPv6, st.Country, st.Colo, st.NodeCity
			if st.OpenVPNMode && st.OpenVPNNode != nil {
				// The relay is the egress; the carrier's WARP country is not.
				// Older sessions saved that carrier country into Country, so
				// the node's ISO code is the only trustworthy flag source.
				if ncc := strings.ToUpper(st.OpenVPNNode.CountryShort); ncc != "" {
					cc = ncc
				}
				colo, city = "", ""
			}
			if probe, perr := fetchSessionProbe(st.MixedPort, st.Family); perr == nil {
				tunnelFails = 0
				if probe.ExitIP != "" {
					exIP = probe.ExitIP
				}
				if probe.ExitIPv6 != "" {
					exIPv6 = probe.ExitIPv6
				}
				if probe.Country != "" {
					cc = probe.Country
				}
				if probe.Colo != "" {
					colo = probe.Colo
				}
				if probe.NodeCity != "" {
					city = probe.NodeCity
				}
			} else {
				tunnelFails++
			}
			if d, err := core.ProxyDelay(st.APIPort, "WARP", "http://www.gstatic.com/generate_204"); err == nil {
				lat = d
			}
			// The live rate comes from differencing the core's cumulative
			// counters between two polls; see rateFromTotals for why the
			// per-event "up"/"down" field must not be painted as a rate.
			if upT, downT, tErr := core.TrafficTotals(st.APIPort); tErr == nil {
				up, down = u.m.rateFromTotals(upT, downT, time.Now())
			}
			// Ownership decides who is allowed to repair, and it is decided by
			// the claim: this GUI only gets it when nobody else holds it -
			// which in practice means the detached guard from a CLI connect
			// keeps the job it already has, and this window stays a watcher.
			// Only a session with no living owner (the guard killed outright,
			// then no process caught it) leaves the claim free for this tick.
			// "Auto repair" is the user's switch over all of this: off means the
			// session is left alone, and this window does not even claim it, so
			// nobody else stands aside for a window that has opted out.
			ownsHealth := false
			if u.m.set.AutoRepair {
				ownsHealth = claimHealthOwner(os.Getpid())
			}

			// Tunnel death: the state says Connected but the data plane has
			// not answered three probes in a row. Repair it first - rotate to
			// another cached endpoint - and only stop when nothing left can
			// carry traffic. Disconnecting used to be the first move, which
			// put every repair on the user as another click, and the same dead
			// endpoint answered that click because only a failing verify ever
			// marked it dead. Never fires while a connect/disconnect/switch is
			// in flight: those own the state. Never fires unowned either -
			// another process already owns repair, and doing it anyway is how
			// two schedules end up killing each other's cores.
			if tunnelFails >= tunnelFailLimit && ownsHealth && !u.m.working && !u.m.connecting && u.repairing.CompareAndSwap(false, true) {
				tunnelFails = 0
				openvpnSession := st.OpenVPNMode
				u.sync(func() {
					if openvpnSession {
						u.addLog("数据面无响应（VPN Gate 出口失效）：正在更换出口节点…", true)
					} else {
						u.addLog("数据面无响应（端点已失效）：正在自动切换到备用端点…", true)
					}
				})
				go func(st clientState) {
					defer u.repairing.Store(false)
					logf := func(s string) {
						u.sync(func() { u.addLog(s, false) })
					}
					var (
						newState clientState
						ok       bool
					)
					if st.OpenVPNMode {
						// Relay first: a VPN Gate node churns far faster than the
						// WARP underlay, and rotating the underlay would silently
						// drop the exit the user chose.
						newState, ok = repairOpenVPNOnce(u.ctx, st, logf)
					} else {
						opts := optionsFromState(st)
						tried := map[string]bool{}
						newState, ok = repairOnce(u.ctx, opts, st.Endpoint, tried, logf)
						if !ok {
							// Every cached candidate failed too: the cache is
							// stale as a whole. One fresh scan, then admit defeat.
							logf("缓存端点全部失活，重新扫描…")
							opts.scanNow = true
							newState, ok = repairOnce(u.ctx, opts, st.Endpoint, tried, logf)
						}
					}
					if ok {
						u.sync(func() {
							u.stateEpoch.Add(1)
							u.m.status = newState
							u.m.connected = true
							u.addLog("已自动恢复：新端点 "+newState.Endpoint, false)
							u.invalidate()
						})
						return
					}
					giveUp(logf)
					u.sync(func() {
						u.stateEpoch.Add(1)
						u.m.connected = false
						u.m.connecting = false
						u.m.working = false
						if st2, lerr := loadState(); lerr == nil {
							u.m.status = st2
						}
						u.addLog("隧道已断开：代理已恢复、核心已停止。请重新点击连接", true)
						u.invalidate()
					})
				}(st)
			}
		} else {
			tunnelFails = 0
			// Idle: the tiles show the machine itself. Latency is a direct
			// TCP handshake; the public geo probe is throttled once it has an
			// answer (every 15th tick ≈ 30s) but retries briskly until the
			// first success, so a failed first lookup does not blank the tile
			// for half a minute.
			lat = directLatency()
			interval := 15
			if lip == "" {
				interval = 3
			}
			if localTick%interval == 1 {
				if ip, cc, city, err := fetchLocalProbe(); err == nil {
					lip, lcc, lcity = ip, cc, city
				}
			}
			localTick++
		}
		u.sync(func() {
			if u.stateEpoch.Load() != epoch {
				// A connect/disconnect/repair landed while this tick was
				// probing; its snapshot is older than the state already shown.
				return
			}
			// Persist a CONFIRMED exit once, for every mode (not just
			// OpenVPN). Otherwise each tick re-reads the WARP carrier's US
			// from state.json, a successful probe paints GB, and the next
			// failed probe falls back to US — the US/GB flicker.
			if st.Connected && ((cc != "" && st.Country != cc) || (exIPv6 != "" && st.ExitIPv6 != exIPv6)) {
				st.Country, st.Colo, st.NodeCity, st.ExitIP, st.ExitIPv6 = cc, colo, city, exIP, exIPv6
				_ = saveState(st)
			}
			st.ExitIP, st.ExitIPv6, st.Country, st.Colo, st.NodeCity = exIP, exIPv6, cc, colo, city
			u.m.status = st
			u.m.proxyBlocker = blocker
			// Keep watching the host proxy for the whole session. Another client
			// (v2rayN rewrites WinINET on its own timer) can take it away minutes
			// after connect; the tunnel stays up, the window keeps saying 已连接,
			// and every browser goes out directly — the user believes they are on
			// Psiphon while their ISP sees the real address.
			if u.m.connected && !st.TUN && !st.NoProxy && st.MixedPort > 0 {
				if !core.SystemProxyEnabledAt(st.MixedPort) {
					if !u.m.proxyLost {
						u.m.proxyLost = true
						u.addLog(trf("系统代理已被其它程序改动，当前流量可能未经过隧道（应为 127.0.0.1:%d）", st.MixedPort), true)
					}
				} else if u.m.proxyLost {
					u.m.proxyLost = false
					u.addLog(tr("系统代理已恢复，流量重新经过隧道"), false)
				}
			} else if u.m.proxyLost {
				u.m.proxyLost = false
			}
			// While an attempt is in flight the pipeline owns this flag. A poll
			// that read state.json before the cancel landed must not flip the
			// button back to "已连接" afterwards — that is the "cancelled, then
			// suddenly connected" report.
			if !u.m.connecting && !u.m.cancelling && !u.m.working {
				u.m.connected = st.Connected
			}
			// Recompute on a slow cadence, not just when empty: a machine that
			// gains a Docker/WSL adapter mid-session would otherwise keep
			// advertising a 172.x address that no phone can reach, and a Wi-Fi
			// switch changes the answer too. Enumerating adapters is a few
			// hundred microseconds, so every 30s is free.
			if u.m.localLan == "" || localTick%15 == 0 {
				if ip := localLanIP(); ip != "" {
					u.m.localLan = ip
				}
			}
			// Periodic stale-proxy sweep. The startup heal runs while an orphan
			// core from a killed session may still hold the port, so it sees a
			// listener and backs off; that core then dies and the host proxy is
			// left pointing at nothing. Re-checking once a minute while idle
			// catches that window without ever touching a live session.
			if time.Since(u.lastHealAt) > time.Minute &&
				!u.m.connected && !u.m.connecting && !u.m.working {
				u.lastHealAt = time.Now()
				port := u.m.set.MixedPort
				go func() {
					if healProxyIfStale(port) {
						u.sync(func() {
							u.addLog(trf("已清理残留的系统代理（127.0.0.1:%d，端口已无监听）", port), false)
						})
					}
				}()
			}
			if lip != "" {
				u.m.localIP, u.m.localCC, u.m.localCity = lip, lcc, lcity
			}
			if lat >= 0 {
				u.m.latency = lat
				u.m.samples = append(u.m.samples, lat)
				if len(u.m.samples) > 120 {
					u.m.samples = u.m.samples[len(u.m.samples)-120:]
				}
			}
			if up >= 0 && down >= 0 {
				u.m.upRates = append(u.m.upRates, up)
				u.m.downRates = append(u.m.downRates, down)
				if len(u.m.upRates) > 120 {
					u.m.upRates = u.m.upRates[len(u.m.upRates)-120:]
				}
				if len(u.m.downRates) > 120 {
					u.m.downRates = u.m.downRates[len(u.m.downRates)-120:]
				}
				if up > u.m.peakUp {
					u.m.peakUp = up
				}
				if down > u.m.peakDown {
					u.m.peakDown = down
				}
			}
			if !st.Connected && (len(u.m.upRates) > 0 || len(u.m.downRates) > 0 || !u.m.trafficAt.IsZero()) {
				u.m.upRates, u.m.downRates = nil, nil
				u.m.peakUp, u.m.peakDown = 0, 0
				u.m.sessionUp, u.m.sessionDown = 0, 0
				u.m.trafficUp, u.m.trafficDown, u.m.trafficAt = 0, 0, time.Time{}
				u.m.shareBytes = [5]int64{}
				u.m.shareTotal = 0
			}
			// Never clobber the busy flag while a connect/disconnect is in
			// flight: first-use connects spend minutes scanning, and wiping
			// the spinner every poll made the button look dead and allowed
			// double-clicks to start overlapping connects.
			if !st.Connected && !u.m.working {
				u.m.connecting = false
			}
			u.invalidate()
		})
	}
}

type spinAction uint8

const (
	spinNone spinAction = iota
	spinKeyBox
	spinFull
)

// nextSpinAction decides what (if anything) the 16ms UI heartbeat should
// invalidate on this tick while advancing m.spin for active animations.
// Page transitions run first at ~60fps for every page/state so returning to Home
// during connect slides the full view smoothly instead of stalling behind
// key-box-only repaints and jumping upward when the transition ends.
func (u *natUI) nextSpinAction(now time.Time, hidden bool) spinAction {
	if !hidden && !u.pageAnimAt.IsZero() && now.Sub(u.pageAnimAt) < 200*time.Millisecond {
		u.m.spin++
		return spinFull
	}
	if u.m.connecting || u.m.working {
		u.m.spin++
		if hidden {
			return spinNone
		}
		if u.m.page == "home" {
			// Only the key itself animates; the cards, the rail and the
			// wallpaper are unchanged from the frame already on screen.
			// Invalidating the whole window 60 times a second made every
			// click wait behind a full repaint, which is the "cursor turns
			// into a spinning ring" report. Ask for the key's box instead,
			// and fall back to a full frame whenever that box is unknown.
			// 30fps, not 60: the key breathes on a 2-4s cycle and the pulse
			// rings expand over 2.4s, so half the frames are indistinguishable
			// while the CPU cost of the animation halves.
			if u.m.spin%2 != 0 {
				return spinNone
			}
			return spinKeyBox
		}
		if u.m.page == pageNodes && u.subDelayBusy.Load() && u.m.spin%3 == 0 {
			return spinFull
		}
		return spinNone
	}
	// The subscription latency test turns a per-node spinner; ~20fps
	// (every 3rd tick) is smooth enough and only runs while testing.
	if u.m.page == pageNodes && u.subDelayBusy.Load() {
		u.m.spin++
		if u.m.spin%3 == 0 && !hidden {
			return spinFull
		}
		return spinNone
	}
	if u.m.page == "home" {
		// The breathing glow needs ~7.5fps. The map's focus transition is
		// time-based, so it needs a frame every tick while it is in
		// flight — and nothing at all once it settles. Asking for the map
		// even when idle is what would turn an idle client into a CPU
		// heater.
		u.m.spin++
		if hidden {
			return spinNone
		}
		if u.mapMoving() {
			return spinFull
		}
		if u.m.spin%8 == 0 {
			return spinFull
		}
		return spinNone
	}
	return spinNone
}

func (u *natUI) spinLoop() {
	// 16ms (~60fps) drives the page-switch slide and connect key while a
	// connect/disconnect is in flight. On the home page the hexagon's slow
	// breathing glow (2.2-4.5s cycles) only needs ~7.5fps (every 8th tick), so
	// idle repaints cost half what they did at 15fps on old machines; other
	// pages cost nothing when nothing animates.
	t := time.NewTicker(16 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-u.ctx.Done():
			return
		case <-t.C:
		}
		u.sync(func() {
			switch u.nextSpinAction(time.Now(), u.windowHidden()) {
			case spinFull:
				u.invalidate()
			case spinKeyBox:
				if u.invalidateKeyBox() {
					return
				}
				u.invalidate()
			}
		})
	}
}

// windowHidden reports a minimised or hidden window. Painting a window nobody
// can see is the last idle cost worth removing: the home page repaints ~7.8fps
// for its breathing glow and the connect button runs at 60fps, which a
// background client should not pay.
func (u *natUI) windowHidden() bool {
	if u.mw == nil || !u.mw.Visible() {
		return true
	}
	h := u.mw.Handle()
	if h == 0 {
		return true
	}
	r, _, _ := proc("IsIconic").Call(uintptr(h))
	return r != 0
}

func (u *natUI) reloadEndpoints(force bool) {
	proto := u.m.proto
	outer, inner := u.m.outerProto, u.m.innerProto
	if force {
		go func() {
			if !u.rescanBusy.CompareAndSwap(false, true) {
				u.sync(func() { u.addLog(tr("已有扫描在进行中，忽略重复点击"), false) })
				return
			}
			defer u.rescanBusy.Store(false)
			opts := defaultConnectOptions(proto, false, true)
			if proto == protoWWarp || proto == protoMASQUEMASQUE {
				// Mirror runConnectCmd's chain normalisation: a chained scan is
				// the inner scan through an auto-picked outer endpoint, never
				// a scan of "wwarp" / "masque-mm" as a wire protocol.
				chainLabel := "WARP-in-WARP"
				if proto == protoMASQUEMASQUE {
					outer, inner = protoMASQUE, protoMASQUE
					chainLabel = "MASQUE-in-MASQUE"
				}
				opts.outerProto = outer
				opts.innerProto = inner
				if err := ensureAccount(u.ctx, opts); err != nil {
					u.sync(func() {
						u.addLog("账号加载失败: "+err.Error(), true)
						u.invalidate()
					})
					return
				}
				u.sync(func() { u.addLog("["+chainLabel+"] 选择外层端点…", false) })
				endpoint, err := pickOuterEndpoint(u.ctx, opts)
				if err != nil {
					u.sync(func() {
						u.addLog("外层端点获取失败: "+err.Error(), true)
						u.invalidate()
					})
					return
				}
				opts.through = endpoint
				opts.proto = opts.outerProto
				u.sync(func() {
					u.addLog(fmt.Sprintf("["+chainLabel+"] 外层端点 %s，扫描内层端点…", endpoint), false)
				})
			}
			u.sync(func() { u.addLog("重新扫描 WARP 端点（可能需要 1-2 分钟）…", false) })
			_, _, err := runCachedScan(u.ctx, opts)
			u.sync(func() {
				if err != nil {
					u.addLog("扫描失败: "+err.Error(), true)
				} else {
					u.addLog("扫描完成", false)
				}
				u.applyEndpoints(proto)
				u.invalidate()
			})
		}()
		return
	}
	u.applyEndpoints(proto)
}

// vpnPoolLogMax is how many refresh-progress lines the OpenVPN picker keeps.
// The popup shows this tail; the complete run is still in m.logs, so trimming
// here costs nothing and keeps the popup readable during a slow scan.
const vpnPoolLogMax = 5

// vpnPoolLogLine is one line of the OpenVPN picker's refresh log. The time is
// captured here, not at paint time, so the tail keeps real spacing instead of
// every line claiming to have happened in the same frame.
type vpnPoolLogLine struct {
	at   time.Time
	text string
	err  bool
}

// vpnPoolStep advances the OpenVPN picker's refresh and records it in three
// places that must never disagree: the popup's own progress log, the status
// note (read by the empty state) and the global log.
// Callers replace the old pair of `vpnPoolNote = …` + `addLog(…)`, which is
// exactly how the popup ended up with a note and no history.
func (u *natUI) vpnPoolStep(note, logLine string, isErr bool) {
	if note != "" {
		u.m.vpnPoolNote = note
	}
	if logLine == "" {
		logLine = note
	}
	if logLine != "" {
		u.m.vpnPoolLog = append(u.m.vpnPoolLog, vpnPoolLogLine{
			at: time.Now(), text: logLine, err: isErr,
		})
		if len(u.m.vpnPoolLog) > vpnPoolLogMax {
			u.m.vpnPoolLog = u.m.vpnPoolLog[len(u.m.vpnPoolLog)-vpnPoolLogMax:]
		}
		u.addLog(logLine, isErr)
	}
	u.m.vpnPoolAt = time.Now()
	u.invalidate()
}

// vpnPoolBegin clears the popup log for a fresh 刷新节点 run. Every run starts
// with an empty tail instead of appending to the previous one: a log that keeps
// growing across runs makes "did this refresh work" unanswerable.
func (u *natUI) vpnPoolBegin() {
	u.m.vpnPoolLog = nil
	u.m.vpnPoolAt = time.Now()
}

// refreshVPNGatePool reloads the VPN Gate country list for the OpenVPN region
// dropdown. The cached list answers immediately; a stale or empty cache is
// refreshed off-thread. The fetch tries direct HTTPS, then the live mixed port,
// then a throwaway WARP tunnel — the last one is what makes the list work on
// networks that block vpngate.net (and when the selected WARP endpoint died).
// force (optional) skips the cache age check, for the popup's retry action.
func (u *natUI) refreshVPNGatePool(force ...bool) {
	if u.m.vpnPoolBusy {
		if len(force) > 0 && force[0] {
			u.vpnPoolStep(tr("VPN Gate 节点正在刷新中…"), "", false)
		}
		return
	}
	forced := len(force) > 0 && force[0]
	nodes, at := loadVPNGateCache()
	stale := forced || len(nodes) == 0 || time.Since(at) >= vpnGateCacheTTL
	if len(nodes) > 0 {
		u.m.vpnNodes = nodes
		u.m.vpnCountries = vpnGateCountries(nodes)
	}
	if !stale {
		u.invalidate()
		return
	}
	u.vpnPoolBegin()
	u.m.vpnPoolBusy = true
	u.vpnPoolStep(tr("正在获取 VPN Gate 节点…"),
		trf("刷新节点：从 %d 个源并发拉取列表…", 2), false)
	go func() {
		fresh, route, err := u.fetchVPNGatePool()
		if len(fresh) > 0 {
			// Replace, never accumulate. VPN Gate's list is live: a relay that
			// is absent from this snapshot may already be offline, so carrying
			// it forward from an earlier fetch would offer dead exits and make
			// 刷新 meaningless. What a refresh delivers is exactly what the API
			// says right now.
			fresh = capVPNGatePool(fresh)
			saveVPNGateCache(fresh)
			// Paint before the second pass. The cheap sources already answered;
			// holding the list back for a tunnel handshake would reintroduce
			// exactly the delay this refresh exists to remove.
			u.sync(func() {
				u.m.vpnNodes = fresh
				u.m.vpnCountries = vpnGateCountries(fresh)
				// A refresh is a pure list fetch: rows stay 未检测 until the
				// user presses 延迟测试. No TCP probe runs here.
				u.m.vpnMeasured = false
				u.vpnPoolStep(tr("正在从其他出口补充节点…"),
					trf("节点获取成功：%d 个节点，%d 个国家（%s）",
						len(fresh), len(u.m.vpnCountries), tr(route)), false)
			})
			fresh = u.supplementVPNGatePool(fresh)
		}
		u.sync(func() {
			u.m.vpnPoolBusy = false
			switch {
			case len(fresh) > 0:
				// Already painted; the supplement may have replaced the slice.
				u.m.vpnNodes = fresh
				u.m.vpnCountries = vpnGateCountries(fresh)
				u.m.vpnMeasured = false
				u.vpnPoolStep(trf("刷新完成：%d 个节点，%d 个国家",
					len(fresh), len(u.m.vpnCountries)), "", false)
			case len(u.m.vpnNodes) == 0:
				if err != nil {
					u.vpnPoolStep(trf("节点列表获取失败：%s（点击重试）", vpnShortErr(err)),
						trf("VPN Gate 节点获取失败：%s", vpnShortErr(err)), true)
				} else {
					u.vpnPoolStep(tr("节点列表获取失败：请点击重试"),
						tr("VPN Gate 节点获取失败：节点列表为空"), true)
				}
			default:
				// Keep the stale countries usable; the note is only shown when
				// the popup has nothing else to display.
				u.m.vpnPoolNote = ""
				if err != nil {
					u.vpnPoolStep("",
						trf("VPN Gate 节点刷新失败：%s（沿用缓存列表）", vpnShortErr(err)), true)
				} else {
					u.vpnPoolStep("", trf("刷新完成：沿用缓存列表 %d 个节点", len(u.m.vpnNodes)), false)
				}
			}
		})
	}()
}

// supplementVPNGatePool unions in the relays visible from a second egress and
// returns the list to show.
//
// Why this is worth a tunnel: measured 2026-12-10, a mainland fetch and a
// GitHub runner fetch taken three minutes apart had only 10 of ~99 relays in
// common — union 185, with HR/MX/PE only visible from the runner and AR/ES/PH/
// UA/VN only from the mainland. VPN Gate hands out a different subset per
// source address, so a single vantage point can only ever see part of the pool.
// The client's own second vantage point is the tunnel it already knows how to
// build: the same API through the WARP underlay (or an imported subscription
// node) returns relays the direct fetch was never shown.
//
// This is a same-refresh union, not accumulation: both lists describe what the
// API says now, and the result is saved as one snapshot with one timestamp.
//
// Failure is silent by design. The cheap sources already painted a usable list;
// a dead tunnel must not turn a successful refresh into an error.
func (u *natUI) supplementVPNGatePool(base []vpnGateNode) []vpnGateNode {
	extra, label, err := u.fetchVPNGatePoolFromOtherEgress()
	if err != nil {
		u.sync(func() {
			u.vpnPoolStep("", trf("%s 视角补充失败：%s（沿用当前列表）", tr("其他出口"), vpnShortErr(err)), false)
		})
		return base
	}
	if len(extra) == 0 {
		return base
	}
	merged := capVPNGatePool(unionVPNGateNodes(base, extra))
	// Count by key, not by length: capVPNGatePool may drop relays when the union
	// hits vpnGateMaxNodes, so a length comparison would report "no new nodes"
	// for a pass that actually replaced the pool.
	had := make(map[string]bool, len(base))
	for _, n := range base {
		had[n.dedupeKey()] = true
	}
	added := 0
	for _, n := range merged {
		if !had[n.dedupeKey()] {
			added++
		}
	}
	if added == 0 {
		u.sync(func() {
			u.vpnPoolStep("", trf("%s 视角没有新增节点（看到 %d 个）", tr(label), len(extra)), false)
		})
		return base
	}
	saveVPNGateCache(merged)
	u.sync(func() {
		u.m.vpnNodes = merged
		u.m.vpnCountries = vpnGateCountries(merged)
		u.m.vpnMeasured = false
		u.vpnPoolStep("", trf("%s 视角补充 %d 个节点，合计 %d 个",
			tr(label), added, len(merged)), false)
	})
	return merged
}

// fetchVPNGatePoolFromOtherEgress fetches the same list through an egress other
// than the host's own address. Subscription mode uses its imported node;
// everything else uses a throwaway WARP tunnel on the protocol the user
// actually connects with.
func (u *natUI) fetchVPNGatePoolFromOtherEgress() ([]vpnGateNode, string, error) {
	if u.m.set.ConnMode == "subscription" {
		fronts := subscriptionFronts(u.m.set)
		if len(fronts) == 0 {
			return nil, "", fmt.Errorf("订阅模式还没有导入节点，请先在「节点」页导入订阅")
		}
		return fetchVPNGateViaSubscriptionRace(u.ctx, u.m.set.CustomProxies, fronts)
	}
	// allowScan=false: this runs after the list is already on screen, so it may
	// use a cached endpoint but must never start a scan.
	nodes, err := u.fetchVPNGatePoolViaWARP(false)
	if err != nil {
		return nil, "", err
	}
	return nodes, "WARP 隧道", nil
}

// loadVPNGateCacheOnly fills the picker from the on-disk cache. No network
// request, no classification lookup and no TCP probe: startup, switch toggle
// and opening the region picker must never fetch or measure anything. Only the
// 刷新 button may fetch live data, and only 延迟测试 may measure a node.
// loadVPNGateCacheOnly loads the cached pool WITHOUT touching the disk on the
// caller's thread. The cache file is ~2 MB of base64 OpenVPN profiles, and
// unmarshalling it took 200-300ms — on the GUI thread that was the longest
// frame in the log ("最长 316ms") and the reason opening the region picker felt
// dead. It is parsed once per run on a worker; later calls reuse the result.
func (u *natUI) loadVPNGateCacheOnly() {
	if u.m.vpnCacheTried {
		return
	}
	u.m.vpnCacheTried = true
	go func() {
		nodes, _ := loadVPNGateCache()
		if len(nodes) == 0 {
			return
		}
		u.sync(func() {
			u.m.vpnNodes = nodes
			u.m.vpnCountries = vpnGateCountries(nodes)
			// A fresh read carries no measurements: rows show 未检测 until the
			// user runs the manual OpenVPN handshake/speed test.
			u.m.vpnMeasured = false
			u.invalidate()
		})
	}()
}

// fetchVPNGatePool pulls the node list and classifies it off the GUI thread.
// It deliberately does NOT measure latency: a refresh is a pure list fetch.
// The only latency/speed numbers shown are real OpenVPN handshake + download
// results produced by the manual 延迟测试 button.
func (u *natUI) fetchVPNGatePool() ([]vpnGateNode, string, error) {
	// Race the cheap sources instead of walking them in order.
	//
	// The old chain was direct → proxy → subscription/WARP, and on a blocked
	// network the first hop can only time out: its full 6s budget was spent
	// before the route that works was even started. Now the cloud pool (a CDN
	// file that needs no tunnel), the direct API and — when a session is up —
	// the running core's mixed port all start at once. The first answer paints
	// the list, anything else landing inside the grace window is merged in, and
	// the union is strictly more relays than any one of them sees.
	routes := []vpnGateRoute{
		vpnGateCloudRoute(),
		vpnGateCSVRoute("直连", fetchVPNGateDirect),
	}
	proxyPort := 0
	if st, lerr := loadState(); lerr == nil && st.Connected && st.MixedPort > 0 {
		proxyPort = st.MixedPort
		routes = append(routes, vpnGateCSVRoute("本机代理", func(ctx context.Context) ([]byte, error) {
			return fetchVPNGateViaProxy(ctx, proxyPort)
		}))
	}
	nodes, labels, errs := raceVPNGateRoutes(u.ctx, routes, vpnGateRaceGrace, func(msg string) {
		u.sync(func() { u.vpnPoolStep("", msg, false) })
	})
	routeErrs := joinVPNGateErrs(errs)
	if len(nodes) > 0 {
		// Classify through the proxy when there is one: ip-api is blocked on
		// exactly the networks where the direct fetch failed.
		var client *http.Client
		if proxyPort > 0 {
			client = vpnGateProxyClient(proxyPort, 15*time.Second)
		}
		u.classifyVPNGatePool(nodes, client)
		sortVPNGateNodesByLatency(nodes)
		return nodes, strings.Join(labels, "+"), nil
	}

	// Subscription mode has no WARP tunnel to fall back on, and building one
	// here would contradict the mode. The honest fallback is the mode's own
	// first hop: fetch through the imported node the session would use. Without
	// this, a network that blocks vpngate.net directly left subscription mode
	// with no way to refresh the exit pool at all ("无法拉取节点").
	if u.m.set.ConnMode == "subscription" {
		u.sync(func() {
			u.vpnPoolStep(tr("直连不可用，正在经订阅节点获取节点…"), "", false)
		})
		var lastErr error
		fronts := subscriptionFronts(u.m.set)
		for i, front := range fronts {
			if i > 0 {
				prev := fronts[i-1]
				u.sync(func() {
					u.vpnPoolStep("", trf("前置节点 %s 不可用，换下一个…", prev), false)
				})
			}
			nodes, serr := fetchVPNGateViaSubscription(u.ctx, u.m.set.CustomProxies, front)
			if serr == nil {
				return nodes, "订阅节点", nil
			}
			lastErr = serr
		}
		if lastErr == nil {
			lastErr = fmt.Errorf("没有可用于抓取的订阅节点")
		}
		return nil, "", fmt.Errorf("%s；订阅节点: %s", routeErrs, vpnShortErr(lastErr))
	}
	u.sync(func() {
		u.vpnPoolStep(tr("直连不可用，正在经 WARP 获取节点…"), "", false)
	})
	nodes, werr := u.fetchVPNGatePoolViaWARP(true)
	if werr != nil {
		return nil, "", fmt.Errorf("%s；WARP: %s", routeErrs, vpnShortErr(werr))
	}
	return nodes, "WARP 隧道", nil
}

// classifyVPNGatePool runs the two-source IP classification. proxyClient is
// non-nil when the pool itself was fetched through the local proxy.
func (u *natUI) classifyVPNGatePool(nodes []vpnGateNode, proxyClient *http.Client) {
	u.sync(func() {
		u.vpnPoolStep(tr("正在识别家宽/机房节点…"),
			trf("识别节点类型：%d 个节点待分类…", len(nodes)), false)
	})
	client := proxyClient
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	enrichCtx, cancel := context.WithTimeout(u.ctx, 25*time.Second)
	defer cancel()
	_, _ = enrichVPNGateClasses(enrichCtx, client, nodes)
}

// fetchVPNGatePoolViaWARP builds a throwaway tunnel on the protocol the user
// actually connects with and fetches through it. The endpoint preference is the
// user's selected endpoint first, then the last endpoint that ever worked, then
// the cached scan — a half-dead selection costs one handshake, not the fetch.
//
// allowScan=false is for the supplementary second pass: a refresh must never
// start a one-to-two-minute endpoint scan for a list the user did not ask to
// wait for. Without a cached scan the pass simply reports "no endpoint" and the
// refresh keeps the list it already has.
func (u *natUI) fetchVPNGatePoolViaWARP(allowScan bool) ([]vpnGateNode, error) {
	underlay := u.m.proto
	if protoChained(underlay) {
		underlay = protoAWG
	}
	switch underlay {
	case protoWG, protoAWG, protoMASQUE, protoMASQUEH2:
	default:
		underlay = protoAWG
	}
	opts := defaultConnectOptions(underlay, false, false)
	if err := ensureAccount(u.ctx, opts); err != nil {
		return nil, err
	}
	var results []cachedEndpoint
	if cs, ok := cachedScanFor(underlay, scanFamilyV6()); ok {
		results = cs.Results
	}
	prefer := u.m.pin
	if st, err := loadState(); err == nil && st.Endpoint != "" && prefer == "" && st.Proto == underlay {
		prefer = st.Endpoint
	}
	run := mustParseProto(underlay)
	if len(results) == 0 {
		// No scan cache to fall back on. Try the remembered endpoint first —
		// it is usually still alive and a scan costs one to two minutes — but a
		// dead selection must not end the fetch: scan and try again instead.
		quickErr := error(nil)
		if prefer != "" || loadVPNGateUnderlay() != "" {
			if nodes, err := fetchVPNGateNodesViaWARP(u.ctx, nil, run, prefer); err == nil {
				return nodes, nil
			} else {
				quickErr = err
				// Both remembered endpoints were just proved dead; spending a
				// slot on them again after the scan would waste a third of the
				// retry budget.
				prefer = ""
			}
		}
		if !allowScan {
			if quickErr != nil {
				return nil, quickErr
			}
			return nil, fmt.Errorf("没有可用的 WARP 端点")
		}
		u.sync(func() {
			u.vpnPoolStep(tr("正在扫描 WARP 端点（约 1-2 分钟）…"), "", false)
		})
		fresh, _, err := runCachedScan(u.ctx, opts)
		if err != nil {
			if quickErr != nil {
				return nil, fmt.Errorf("%s；扫描: %s", vpnShortErr(quickErr), vpnShortErr(err))
			}
			return nil, err
		}
		results = fresh
	}
	// Bound the whole attempt: a dead peer makes every round-trip wait for its
	// timeout, and two endpoints can hold the "正在获取" note for minutes.
	fctx, fcancel := context.WithTimeout(u.ctx, 50*time.Second)
	nodes, ferr := fetchVPNGateNodesViaWARP(fctx, results, run, prefer)
	fcancel()
	if ferr == nil {
		return nodes, nil
	}
	// The cached endpoints carried nothing. That is the normal state after the
	// network moved (or after a bad scan): a WireGuard tunnel to a dead peer
	// still "starts", so the cache keeps claiming the endpoint is working.
	// One forced rescan and one retry — this is what makes WARP mode able to
	// fetch the list again instead of reporting failure forever.
	if allowScan && len(results) > 0 {
		u.sync(func() {
			u.vpnPoolStep(tr("缓存端点无法转发，重新扫描 WARP 端点（约 1-2 分钟）…"), "", false)
		})
		scanOpts := opts
		scanOpts.scanNow = true
		fresh, _, serr := runCachedScan(u.ctx, scanOpts)
		if serr == nil && len(fresh) > 0 {
			rctx, rcancel := context.WithTimeout(u.ctx, 50*time.Second)
			nodes, rerr := fetchVPNGateNodesViaWARP(rctx, fresh, run, "")
			rcancel()
			if rerr == nil {
				return nodes, nil
			}
			return nil, fmt.Errorf("%s；重扫后仍失败: %s", vpnShortErr(ferr), vpnShortErr(rerr))
		}
		if serr != nil {
			return nil, fmt.Errorf("%s；重扫: %s", vpnShortErr(ferr), vpnShortErr(serr))
		}
	}
	return nil, ferr
}

// protoOK reports whether the installed core parses this protocol's config.
// Before the probe finishes (or with no core installed) it optimistically
// returns true: the connect pipeline runs the authoritative gate anyway.
func (u *natUI) protoOK(p string) bool {
	if !u.m.coreInstalled || u.m.capab == nil {
		return true
	}
	return u.m.capab[p]
}

// exitOK reports whether the stacked exits (Psiphon / VPN Gate) are available.
// Subscription mode has no WARP tunnel — the imported node is the underlay —
// so the leftover WARP protocol choice must not veto the exits there. WARP
// mode still excludes chained protocols, whose nested tunnel cannot carry a
// third hop.
func (u *natUI) exitOK() bool {
	return u.m.set.ConnMode == "subscription" || !protoChained(u.m.proto)
}

// exitV6OK reports whether an exit can work on an IPv6-only tunnel. Neither
// exit can: VPN Gate relays are IPv4-only (and mihomo's openvpn outbound cannot
// carry a v6 tunnel at all), and Psiphon's own servers are reached over IPv4.
// A v6-only tunnel has no route to either target, so the switches are disabled
// instead of being left to fail after a 30-second connect attempt.
func (u *natUI) exitV6OK() bool {
	return u.m.set.IPFamily != famV6
}

// exitToggleID reports whether id belongs to one of the two stacked-exit
// switches. Those rows stay clickable while disabled so the press can be
// answered with the reason instead of doing nothing (see rowToggle).
func exitToggleID(id string) bool {
	return id == "psiphon" || id == "openvpn"
}

// exitBlockReason explains why the given exit switch cannot be turned on right
// now, in the same terms the settings page uses for its sub line. Empty means
// the switch is available. Kept next to exitOK/exitV6OK so the painter and the
// click handler cannot drift apart — they used to compute this separately.
func (u *natUI) exitBlockReason(id string) string {
	isOVPN := id == "openvpn"
	if !u.exitV6OK() {
		if isOVPN {
			return tr("仅 IPv6 下不可用：VPN Gate 中继只有 IPv4")
		}
		return tr("仅 IPv6 下不可用：Psiphon 服务器经 IPv4 出网")
	}
	if !u.exitOK() {
		if isOVPN {
			return tr("链式协议（双层隧道）下不可叠加 OpenVPN：先切到单层协议")
		}
		return tr("链式协议（双层隧道）下不可叠加 Psiphon：先切到单层协议")
	}
	if isOVPN && !u.protoOK(probeOpenVPNProto) {
		return tr("当前核心不支持 OpenVPN 出站")
	}
	return ""
}

// probeCore stats the core binary and, when present, asks it which protocols
// it can actually parse (`mihomo -t` on a minimal config per protocol). The
// result drives the protocol tiles (unsupported ones are visibly marked) and
// the version line. Runs off the GUI thread; probeCoreCapabilities caches, so
// repeat calls are cheap.
// coreMissingHint explains a missing core in terms the user can act on: the
// two causes look identical in a log line but need different fixes.
func coreMissingHint(dir, bin string) string {
	if _, err := os.Stat(dir); err != nil {
		return tr("内核缺失：当前目录下没有 core 文件夹。请解压整个压缩包后再运行 xehn.exe（不要只把 exe 单独拿出来）。")
	}
	if fi, err := os.Stat(bin); err == nil && fi.Size() == 0 {
		return tr("内核文件 core\\mihomo.exe 是 0 字节（下载或解压中断），请删掉它后用底栏「核心」按钮重新下载。")
	}
	return tr("内核缺失：core\\mihomo.exe 不存在。多数情况是被杀毒软件隔离，请把 XEHN 目录加入白名单后，用底栏「核心」按钮重新下载。")
}

func (u *natUI) probeCore() {
	dir, err := coreDir()
	if err != nil {
		return
	}
	u.sync(func() { u.refreshCoreCard(dir) })
	bin := core.CoreInDir(dir)
	if fi, err := os.Stat(bin); err != nil || fi.Size() == 0 {
		// Say which of the two very different problems this is. "Core missing"
		// has two causes that need opposite fixes: the user ran the bare exe
		// without the rest of the archive, or a security product removed
		// mihomo.exe after extraction.
		u.sync(func() {
			u.addLog(coreMissingHint(dir, bin), true)
		})
		return
	}
	ver, supported, perr := probeCoreCapabilities(bin, dir)
	u.sync(func() {
		u.m.coreVersion = ver
		u.m.capab = supported
		if perr != nil {
			u.addLog("Core 能力探测失败: "+perr.Error(), true)
			// A file that exists but cannot be executed is almost always a
			// security product or Smart App Control, not a broken download.
			// Give the exact recovery steps instead of the generic "请升级核心".
			u.addLog(tr("核心文件存在却无法运行时：请把 XEHN 目录加入杀毒软件白名单；右键 xehn.exe 与 core\\mihomo.exe → 属性 → 勾选「解除锁定」；Windows 安全中心检查「智能应用控制」是否拦截。完成后重启程序"), true)
		} else {
			var ok []string
			for _, r := range protoRuns {
				if supported[r.name] {
					ok = append(ok, protoLabel(r.name))
				}
			}
			u.addLog("Core "+ver+" 就绪，支持协议: "+strings.Join(ok, "、"), false)
		}
		u.invalidate()
	})
}

func (u *natUI) applyEndpoints(proto string) {
	cs, ok := cachedScanFor(proto, scanFamilyV6())
	if !ok || len(cs.Results) == 0 {
		u.m.endpoints = nil
		u.m.scanFresh = false
		return
	}
	u.m.endpoints = cs.Results
	u.m.scanAt = cs.At
	u.m.scanFresh = time.Since(cs.At) < scanTTL
}

// ---------------------------------------------------------------------------
// Actions
// ---------------------------------------------------------------------------

// retryProxySet re-runs the host-side WinINET edit for a live connect whose
// first attempt security software blocked — the user has typically just added
// the client to the suite's trust list. The tunnel itself was already verified
// by the connect, so this only touches the proxy values and the state file.
func (u *natUI) retryProxySet() {
	st, err := loadState()
	if err != nil || !st.Connected || st.MixedPort == 0 {
		return
	}
	u.sync(func() { u.addLog("重新设置系统代理…", false) })
	snap, err := core.SetSystemProxy(st.MixedPort)
	if err != nil && proxyHelperAllowed() {
		u.sync(func() { u.addLog("请求管理员授权设置系统代理（仅本次需要 UAC 确认）…", false) })
		if herr := core.SetSystemProxyElevated(st.MixedPort); herr == nil {
			err = nil
		}
	}
	if err != nil {
		u.sync(func() { u.addLog("系统代理仍被拦截: "+err.Error(), true) })
		return
	}
	if raw, jerr := json.Marshal(snap); jerr == nil {
		st.ProxySnap = raw
	}
	st.ProxyWarn = ""
	if serr := saveState(st); serr != nil {
		u.sync(func() { u.addLog("状态保存失败: "+serr.Error(), true) })
		return
	}
	u.sync(func() { u.addLog("系统代理设置成功", false) })
}

func (u *natUI) addLog(text string, err bool) {
	lv := 0
	if err {
		lv = 2
	}
	u.addLogFull(text, lv, false)
}

// addLogFull appends one line to the log panel.
func (u *natUI) addLogFull(text string, lv int, core bool) {
	u.appendLog(text, lv, core, false)
}

// addLogStage records a line produced by the connection pipeline itself. Those
// lines are the "sessions" view: attempts, endpoint choice, failure and
// disconnect, without the core's own chatter.
func (u *natUI) addLogStage(text string) { u.appendLog(text, 0, false, true) }

// Log retention. The client's own lines are never dropped — a failed connect is
// diagnosed from them and they arrive at human pace. The core's chatter is what
// floods: mihomo logs every connection, rule match and DNS lookup, so an
// unbounded panel grew without limit on a long session (the "memory climbs and
// the UI freezes" report). maxLogLines is the hard ceiling on the whole panel;
// maxCoreLogLines is the budget core lines get when a trim happens, so the
// client's own session lines survive a flood.
const (
	maxCoreLogLines = 3000
	maxLogLines     = 20000
	trimLogTarget   = 12000
)

func (u *natUI) appendLog(text string, lv int, core, stage bool) {
	u.m.logs = append(u.m.logs, natLog{at: time.Now(), text: text, lv: lv, core: core, stage: stage})
	if len(u.m.logs) > maxLogLines {
		u.trimLogs()
	}
	u.m.logRev++
}

// trimLogs keeps the newest lines, giving core chatter at most half the budget
// so the client's own session lines survive a flood. It runs only once the
// panel passes the hard ceiling, so the scan is amortised over thousands of
// appends rather than paid per line.
func (u *natUI) trimLogs() {
	coreBudget := maxCoreLogLines
	out := make([]natLog, 0, trimLogTarget)
	for i := len(u.m.logs) - 1; i >= 0 && len(out) < trimLogTarget; i-- {
		l := u.m.logs[i]
		if l.core {
			if coreBudget == 0 {
				continue
			}
			coreBudget--
		}
		out = append(out, l)
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	u.m.logs = out
}

// logText renders every retained line for the clipboard and diagnostics. The
// panel shows one screenful at a time; copying must not inherit that limit.
func (u *natUI) logText() string {
	var b strings.Builder
	for _, l := range u.m.logs {
		b.WriteString(l.at.Format("2006-01-02 15:04:05 "))
		switch {
		case l.lv == 2:
			b.WriteString("ERR  ")
		case l.lv == 1:
			b.WriteString("WARN ")
		case l.core:
			b.WriteString("CORE ")
		default:
			b.WriteString("INFO ")
		}
		b.WriteString(l.text)
		b.WriteString("\r\n")
	}
	return b.String()
}

// setClipboardText retries the hand-off: a screenshot tool or clipboard manager
// can hold the clipboard open for a few dozen milliseconds, and a one-shot
// SetText then fails while the previous content (often an image) stays behind.
// Clearing first matters too: walk sets only CF_UNICODETEXT, and leftover
// formats from a screenshot otherwise survive and paste back as an image.
func setClipboardText(text string) error {
	var err error
	for i := 0; i < 8; i++ {
		if err = walk.Clipboard().Clear(); err != nil {
			time.Sleep(30 * time.Millisecond)
			continue
		}
		if err = walk.Clipboard().SetText(text); err == nil {
			return nil
		}
		time.Sleep(30 * time.Millisecond)
	}
	return err
}

func (u *natUI) action(id string) {
	m := u.m
	switch {
	case id == "connect":
		if m.connecting {
			// Cancelling is the only sensible meaning of the click while the
			// pipeline runs; swallowing it made the button look dead.
			u.cancelConnect()
			return
		}
		if m.connected {
			u.doDisconnect()
		} else {
			u.doConnect()
		}
	case strings.HasPrefix(id, "proto:"):
		p := strings.TrimPrefix(id, "proto:")
		m.dropOpen = ""
		if p != m.proto {
			// Capability gate: never switch to (let alone render) a protocol
			// the installed core cannot parse — say so instead.
			if !u.protoOK(p) {
				u.addLog(trf("当前 Core 不支持 %s 协议，请升级 Core（Mihomo 官方最新版）", protoLabel(p)), true)
				return
			}
			m.proto = p
			m.pin = ""
			// Nested protocols cannot carry IPv6 (inner MTU is below the v6
			// minimum), so the family follows the capability down to v4 rather
			// than letting the page offer a choice the renderer would ignore.
			// Subscription mode has no WARP tunnel, so the gate skips it.
			if m.set.ConnMode != "subscription" && !protoV6Capable(p) && m.set.IPFamily != famV4 {
				u.mutateSettings(func(s *clientSettings) {
					s.IPFamily = famV4
					s.Pin = ""
				})
			}
			m.scroll = 0
			u.reloadEndpoints(false)
			u.invalidate()
			// Hot switch: a live connection swaps protocols without making
			// the user disconnect by hand first.
			if m.connected {
				u.doSwitch()
			}
		}
	case id == "psiphon":
		if !u.exitV6OK() {
			u.addLog(tr("仅 IPv6 模式下不能启用出口：Psiphon 服务器经 IPv4 出网"), true)
			return
		}
		if !u.exitOK() {
			// The renderer disables this row under a chained protocol; say why
			// instead of letting the press vanish into the void.
			u.addLog(u.exitBlockReason("psiphon"), true)
			return
		}
		m.psiphon = !m.psiphon
		// The two exits replace the same thing; enabling one turns the other
		// off instead of letting a file/UI carry both.
		if m.psiphon {
			m.openvpn = false
			// The stacked exit is v4-only. Clamp the live family now:
			// saveSettings normalizes a copy, so without this the in-memory
			// selector would keep offering a v6 the session cannot carry.
			if m.set.IPFamily != famV4 {
				m.pin = ""
				u.mutateSettings(func(s *clientSettings) {
					s.IPFamily = famV4
					s.Pin = ""
				})
			}
		}
		u.invalidate()
		// Hot switch, like the protocol chips: a live connection swaps its exit
		// without making the user disconnect by hand first.
		if m.connected && u.exitOK() && !m.working && !m.connecting {
			u.doSwitch()
		}
	case id == "openvpn":
		if reason := u.exitBlockReason("openvpn"); reason != "" {
			u.addLog(reason, true)
			return
		}
		m.openvpn = !m.openvpn
		if m.openvpn {
			m.psiphon = false
			// VPN Gate is v4 end to end; clamp the family like Psiphon does.
			if m.set.IPFamily != famV4 {
				m.pin = ""
				u.mutateSettings(func(s *clientSettings) {
					s.IPFamily = famV4
					s.Pin = ""
				})
			}
		}
		u.invalidate()
		if m.openvpn {
			// Manual refresh only. Turning the switch on must not fetch the
			// pool from the network behind the user's back.
			u.loadVPNGateCacheOnly()
		}
		if m.connected && !m.working && !m.connecting {
			u.doSwitch()
		}
	case id == "drop:region", id == "drop:vpnregion", id == "drop:proto", id == "drop:family", id == "drop:preset", id == "drop:homenode", id == "drop:connmode", id == "drop:addmenu", id == "drop:submgr", id == "drop:rank", id == "drop:lang", id == "drop:theme", id == "drop:fontscale":
		which := strings.TrimPrefix(id, "drop:")
		if m.dropOpen == which {
			m.dropOpen = ""
		} else {
			m.dropOpen = which
			if which == "vpnregion" {
				m.vpnScroll = 0
				// Opening the picker never refreshes the pool and never runs a
				// TCP probe. Both actions are triggered only by their buttons.
				u.loadVPNGateCacheOnly()
			}
			if which == "region" {
				m.regionScroll = 0
				u.regionEnsureSelectedVisible()
			}
			if which == "homenode" {
				m.homeNodeScroll = 0
			}
			if which == "submgr" {
				m.subMgrScroll = 0
			}
		}
		u.debugLogf(fmt.Sprintf("action %s -> dropOpen=%q page=%q", id, m.dropOpen, m.page))
		u.invalidate()
	case id == "vpnrefresh":
		u.refreshVPNGatePool(true)
	case id == "vpnprobe":
		u.runVPNProbe()
	case id == "suburl":
		m.dropOpen = ""
		u.importSubscriptionURL()
	case id == "subfile":
		m.dropOpen = ""
		u.importSubscriptionFile()
	case id == "subclip":
		m.dropOpen = ""
		u.importSubscriptionClipboard()
	case id == "subqr":
		m.dropOpen = ""
		u.importSubscriptionQR()
	case id == "subsingle":
		m.dropOpen = ""
		u.importSingleProxy()
	case id == "subrefresh":
		m.dropOpen = ""
		u.refreshSubscriptions()
	case strings.HasPrefix(id, "connmode:"):
		mode := strings.TrimPrefix(id, "connmode:")
		m.dropOpen = ""
		if mode != m.set.ConnMode && (mode == "warp" || mode == "subscription") {
			m.set.ConnMode = mode
			// The family gate depends on the mode (a subscription node carries
			// its own v6 capability): re-clamp the live copy so it matches the
			// normalized file saveSettings writes.
			m.set.normalize()
			m.pin = m.set.Pin
			if err := saveSettings(m.set); err != nil {
				u.addLog(tr("设置保存失败: ")+err.Error(), true)
			}
			label := tr("WARP 模式")
			if mode == "subscription" {
				label = tr("订阅模式")
			}
			u.addLog(tr("模式切换")+": "+label, false)
			m.scroll = 0
		}
		u.invalidate()
	case id == "submode":
		u.toggleConnMode()
	case id == "subnodes":
		// The home-page pill in subscription mode is the front-node selector:
		// the actual picking happens on the node page, which owns the grid.
		u.gotoPage(pageNodes)
	case id == "subdelay":
		u.testSubscriptionDelays()
	case id == "subauto":
		m.dropOpen = ""
		u.toggleSubAuto()
	case strings.HasPrefix(id, "subpick:"):
		m.dropOpen = ""
		u.pickSubscriptionProxy(strings.TrimPrefix(id, "subpick:"))
	case id == "subrefreshcur":
		u.refreshCurrentSub()
	case id == "submgr:import":
		u.subMgrImport()
	case strings.HasPrefix(id, "subswitch:"):
		// "" is the "全部订阅" row, so an empty suffix is a real target.
		u.switchSubscription(strings.TrimPrefix(id, "subswitch:"))
	case strings.HasPrefix(id, "subedit:"):
		u.editSubscription(strings.TrimPrefix(id, "subedit:"))
	case strings.HasPrefix(id, "subdel:"):
		u.deleteSubscription(strings.TrimPrefix(id, "subdel:"))
	case strings.HasPrefix(id, "vpncountry:"):
		// Clicking a COUNTRY NAME does two things and closes nothing:
		//
		//  1. expands that country (so its relays and their numbers are on screen),
		//  2. SELECTS it as the scope of the next 延迟测试.
		//
		// The scope has to be a click on the name, not on the "自动选择" row under
		// it: testing one country then required opening a menu inside a menu, and
		// the popup closed on every selection so the freshly measured numbers
		// could not be seen. 自动选择 (and picking a single node) are the only two
		// actions that close the popup — they answer "I am done choosing".
		cc := strings.TrimPrefix(id, "vpncountry:")
		m.vpnExpanded = cc
		if !strings.EqualFold(m.set.OpenVPNRegion, cc) || m.set.OpenVPNNode != "" {
			u.mutateSettings(func(s *clientSettings) {
				s.OpenVPNRegion = cc
				s.OpenVPNNode = ""
			})
			clearPinnedRelay()
			// A live session must not be re-routed behind the user's back while
			// they are still browsing the list: the region only shapes the next
			// connect / the next 切换. Reconnecting happens on 自动选择 or on a
			// node pick.
		}
		for i, row := range u.vpnPopupRows() {
			if row.kind == vpnRowCountry && row.cc == cc {
				u.vpnEnsureRowVisible(i)
				break
			}
		}
		u.invalidate()
	case strings.HasPrefix(id, "pickvpnnode:"):
		nid := strings.TrimPrefix(id, "pickvpnnode:")
		node, ok := u.vpnNodeByID(nid)
		if !ok {
			return
		}
		m.dropOpen = ""
		if m.set.OpenVPNNode != nid || m.set.OpenVPNRegion != node.CountryShort {
			u.mutateSettings(func(s *clientSettings) {
				s.OpenVPNNode = nid
				s.OpenVPNRegion = node.CountryShort
			})
			// Keep the node itself, not just its key: the next VPN Gate refresh
			// may not carry this address, and a pin that cannot be looked up is
			// a pin the connect silently replaces.
			savePinnedRelay(node)
			if m.connected && m.openvpn && !m.working && !m.connecting {
				u.doSwitch()
			}
		}
		u.invalidate()
	case strings.HasPrefix(id, "pickvpnscope:"):
		// The per-country 自动选择 row: same effect as clicking the country
		// name — select the scope, stay open. Never closes the popup.
		cc := strings.TrimPrefix(id, "pickvpnscope:")
		m.vpnExpanded = cc
		if !strings.EqualFold(m.set.OpenVPNRegion, cc) || m.set.OpenVPNNode != "" {
			u.mutateSettings(func(s *clientSettings) {
				s.OpenVPNRegion = cc
				s.OpenVPNNode = ""
			})
			clearPinnedRelay()
		}
		u.invalidate()
	case strings.HasPrefix(id, "pickvpnregion:"):
		// Reached from 自动选择 only (a country name selects in place and keeps
		// the popup open). Closing here is the point: 自动选择 answers "I am done
		// choosing", so the popup collapses and the choice is visible on the
		// row behind it.
		cc := strings.TrimPrefix(id, "pickvpnregion:")
		m.dropOpen = ""
		if m.set.OpenVPNRegion != cc || m.set.OpenVPNNode != "" {
			u.mutateSettings(func(s *clientSettings) {
				s.OpenVPNRegion = cc
				s.OpenVPNNode = ""
			})
			clearPinnedRelay()
			// The region shapes only the relay: a live OpenVPN session
			// re-applies it by reconnecting.
			if m.connected && m.openvpn && !m.working && !m.connecting {
				u.doSwitch()
			}
		}
		u.invalidate()
	case strings.HasPrefix(id, "pickregion:"):
		cc := strings.TrimPrefix(id, "pickregion:")
		m.dropOpen = ""
		if m.set.PsiphonRegion != cc {
			u.mutateSettings(func(s *clientSettings) { s.PsiphonRegion = cc })
			// The region shapes only a Psiphon exit: like the exit switch, a
			// live Psiphon session re-applies it by reconnecting.
			if m.connected && m.psiphon && u.exitOK() && !m.working && !m.connecting {
				u.doSwitch()
			}
		}
		u.invalidate()
	case strings.HasPrefix(id, "pickfamily:"):
		f := strings.TrimPrefix(id, "pickfamily:")
		m.dropOpen = ""
		if f != famV4 && f != famV6 && f != famBoth {
			u.invalidate()
			return
		}
		if f != famV4 && !u.familyV6OK() {
			if m.psiphon || m.openvpn {
				u.addLog(tr("叠加出口仅支持 IPv4：请先关闭出口"), true)
			} else {
				u.addLog(trf("%s 不支持 IPv6：请先切换协议", protoDisplayName(m.proto)), true)
			}
			u.invalidate()
			return
		}
		if m.set.IPFamily != f {
			u.mutateSettings(func(s *clientSettings) { s.IPFamily = f })
			// normalize drops a pinned node that belongs to the other family.
			m.pin = m.set.Pin
			u.invalidate()
			if m.connected && !m.working && !m.connecting {
				u.doSwitch()
			}
			return
		}
		u.invalidate()
	case id == "copyip":
		if ip := u.displayIP(); ip != "" {
			if err := setClipboardText(ip); err != nil {
				u.addLog(tr("复制失败")+": "+err.Error(), true)
			} else {
				u.addLog(tr("已复制到剪贴板"), false)
			}
			u.invalidate()
		}
	case id == "outer:wg" || id == "outer:awg":
		p := strings.TrimPrefix(id, "outer:")
		if m.outerProto != p && !m.working && !m.connecting {
			m.outerProto = p
			u.invalidate()
			if m.connected && m.proto == protoWWarp {
				u.doSwitch()
			}
		}
	case id == "inner:wg" || id == "inner:awg":
		p := strings.TrimPrefix(id, "inner:")
		if m.innerProto != p && !m.working && !m.connecting {
			m.innerProto = p
			u.invalidate()
			if m.connected && m.proto == protoWWarp {
				u.doSwitch()
			}
		}
	case id == "pin:clear":
		m.pin = ""
		u.mutateSettings(func(s *clientSettings) { s.Pin = "" })
		u.invalidate()
	case strings.HasPrefix(id, "row:"):
		m.pin = strings.TrimPrefix(id, "row:")
		u.mutateSettings(func(s *clientSettings) { s.Pin = m.pin })
		u.invalidate()
	case id == "core":
		u.doCore()
	case id == "rescannow":
		// In subscription mode the refresh button belongs to the node list on
		// screen: re-download the subscriptions. Sweeping WARP endpoints there
		// refreshed a pool the mode never uses.
		if u.m.set.ConnMode == "subscription" {
			u.refreshSubscriptions()
			return
		}
		u.reloadEndpoints(true)
	case id == "logclear":
		u.m.logs = nil
		u.m.logScroll = 0
		u.m.logRev++
		u.invalidate()
	case id == "proxyretry":
		go u.retryProxySet()
	case id == "logcopy":
		if len(u.m.logs) == 0 {
			return
		}
		if err := setClipboardText(u.logText()); err != nil {
			u.addLog(tr("复制失败")+": "+err.Error(), true)
		} else {
			u.addLog(trf("%d 行日志已复制到剪贴板", len(u.m.logs)), false)
		}
		u.invalidate()
	default:
		// Page switcher, settings, about and update: all defined in
		// gui_pages_windows.go, keyed by their id prefix.
		u.actionPages(id)
	}
}

func (u *natUI) doConnect() {
	m := u.m
	if m.connecting || m.working {
		return
	}
	// The stop list is the one thing that outranks the button: a stopped code
	// explains itself instead of starting a pipeline that would fail anyway.
	if m.control.Stopped {
		u.addLog(tr("远程控制：客户端已停用，无法连接"), true)
		u.controlStoppedDialog()
		return
	}
	// TUN without admin cannot work, and the pipeline's own refusal is a single
	// red line with no way forward. Offer the relaunch here instead, before any
	// work starts — the connect button is the place a user actually hits this,
	// so it is the place that has to answer "what do I do about it".
	if m.set.CaptureMode == captureTun && !core.IsElevated() {
		u.addLog(tr("TUN 模式需要管理员权限：请以管理员身份重新运行本程序"), true)
		if u.offerTunElevation() {
			return // this process is exiting; the elevated copy takes over
		}
		// Declined, or the successor never started. Connecting now would only
		// reproduce the same refusal from the pipeline, so stop here and let
		// the user pick 系统代理 or run the exe as administrator.
		return
	}
	m.connecting = true
	m.working = true
	m.cancelling = false
	// A new attempt retires the previous verdict: leaving the old failure note up
	// while the ring spins would describe an attempt that is already over.
	m.connFail = false
	m.connFailMsg = ""
	u.connectAsync()
}

// connectAsync runs the connect pipeline in the background; the caller has
// already set the busy flags (doConnect for a plain connect, doSwitch after
// its disconnect phase finished on the GUI thread).
func (u *natUI) connectAsync() {
	m := u.m
	u.stateEpoch.Add(1)
	m.connectAt = time.Now()
	// The pipeline gets its own context so the button can cancel one attempt
	// without touching the window's lifetime.
	ctx, cancel := context.WithCancel(u.ctx)
	u.connectCancel = cancel
	u.persistSessionAsync()
	o := defaultConnectOptions(m.proto, m.set.CaptureMode == captureTun, m.set.Rescan)
	// Settings-page knobs ride on top of the session choices: ports, DNS,
	// IPv6, MTU, system proxy and split tunnelling.
	m.set.apply(&o)
	// Only an endpoint the user explicitly pinned becomes -pick. Falling back
	// to the best endpoint here would pin the connect to that single
	// candidate: no rotation to the next cached endpoint, no fresh-scan retry
	// - one half-dead endpoint then fails the whole connect (and every
	// protocol's best going half-dead looks like "nothing connects").
	o.pick = m.pin
	// Psiphon / OpenVPN are orthogonal exit switches, never protocols, and are
	// mutually exclusive: V2 wins when both somehow arrive set. In WARP mode
	// they need a plain WG/AWG/MASQUE underlay; in subscription mode the
	// imported node is the underlay, so the leftover proto must not veto them.
	switch {
	case m.openvpn && u.exitOK():
		o.openvpnMode = true
		o.openvpnRegion = m.set.OpenVPNRegion
		o.openvpnNodePin = m.set.OpenVPNNode
	case m.psiphon && u.exitOK():
		o.psiphonMode = true
	}
	if m.proto == protoWWarp {
		// WARP-in-WARP: runConnectCmd normalises this into the engine's chain
		// form (outer carrier + inner tunnel + auto-picked outer endpoint);
		// the GUI only contributes the two protocol choices.
		o.outerProto = m.outerProto
		o.innerProto = m.innerProto
	}
	proto := m.proto
	// Tee the mihomo core's stdout into the log panel: the pipe is drained by a
	// scanner that feeds each line back to the GUI thread, and closes by itself
	// once the core dies (EOF) or the window does (ctx).
	pr, pw := io.Pipe()
	o.coreLog = pw
	// mihomo treats a failed TUN inbound as non-fatal: it logs the error and
	// keeps serving the mixed port, so WaitReady and the tunnel verification
	// both pass while the host has no capture at all. Record the line so the
	// connect result can say "TUN failed" instead of a bare "connected".
	var tunMu sync.Mutex
	var tunErr string
	o.coreTap = func(line string) {
		if strings.Contains(line, "Start TUN listening error") || strings.Contains(line, "configure tun interface") {
			tunMu.Lock()
			tunErr = line
			tunMu.Unlock()
		}
	}
	// A busy session makes the core emit thousands of lines a minute. Posting
	// one u.sync per line blocked the reader on the UI thread and buried the
	// repaint queue — the "after a while the window stops responding" report.
	// Lines are queued instead and flushed in batches; a full queue DROPS rather
	// than blocks, because blocking here would back up into the core's stdout
	// and stall the tunnel itself.
	type coreLine struct {
		lv  int
		msg string
	}
	lines := make(chan coreLine, 1024)
	dropped := 0
	go func() {
		t := time.NewTicker(150 * time.Millisecond)
		defer t.Stop()
		batch := make([]coreLine, 0, 64)
		flush := func() {
			if len(batch) == 0 {
				return
			}
			out := batch
			batch = make([]coreLine, 0, 64)
			u.sync(func() {
				for _, l := range out {
					u.addLogFull(l.msg, l.lv, true)
				}
				if u.m.page == pageLogs {
					u.invalidate()
				}
			})
		}
		for {
			select {
			case <-u.ctx.Done():
				return
			case l, ok := <-lines:
				if !ok {
					flush()
					return
				}
				batch = append(batch, l)
				if len(batch) >= 64 {
					flush()
				}
			case <-t.C:
				flush()
			}
		}
	}()
	go func() {
		// The panel trims at 3000 core lines and drops on a full queue; a
		// failure that happened early is exactly the one that disappears. Keep
		// a complete per-session copy in core.log (rotated at 20 MB) so a
		// report can be diagnosed without reproducing it.
		var coreLog *os.File
		if home, herr := appDir(); herr == nil {
			coreLog = openCoreLog(filepath.Join(home, "core.log"))
		}
		if coreLog != nil {
			defer coreLog.Close()
			fmt.Fprintf(coreLog, "\n===== %s preset=%s =====\n", time.Now().Format("2006-01-02 15:04:05"), o.proxyMode)
		}
		sc := bufio.NewScanner(pr)
		// Closing the read end unblocks the exec copier once the scanner exits
		// (window closed), so the pipe can never wedge the child's stdout.
		defer pr.Close()
		defer close(lines)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			if coreLog != nil {
				_, _ = coreLog.WriteString(line + "\n")
			}
			// The panel is in-memory only. A core that refuses its config (a
			// truncated geosite.dat, a TUN adapter that cannot be created)
			// writes the reason to stderr and nothing else records it, which is
			// why "TUN does not start" had no diagnosable log. Mirror errors and
			// fatals into xehn.log; ordinary connection chatter stays in the
			// panel.
			if strings.Contains(line, "level=error") || strings.Contains(line, "level=fatal") {
				log.Printf("[core] %s", line)
			}
			if o.coreTap != nil {
				o.coreTap(line)
			}
			select {
			case <-u.ctx.Done():
				return
			default:
			}
			lv, msg := parseCoreLine(line)
			select {
			case lines <- coreLine{lv: lv, msg: msg}:
			default:
				dropped++
				if dropped == 1 || dropped%2000 == 0 {
					n := dropped
					u.sync(func() {
						u.addLog(trf("核心日志过多，已丢弃 %d 行（连接不受影响）", n), false)
					})
				}
			}
		}
	}()
	go func() {
		connectStage = u.connectStageHook
		defer func() { connectStage = nil }()
		startedAt := time.Now()
		err := runConnectCmd(ctx, o)
		dur := time.Since(startedAt)
		tunMu.Lock()
		te := tunErr
		tunMu.Unlock()
		_ = pw.Close()
		cancel()
		u.sync(func() {
			u.connectCancel = nil
			u.stateEpoch.Add(1)
			u.m.connecting = false
			u.m.working = false
			u.m.cancelling = false
			u.m.connectAt = time.Time{}
			// Reflect the outcome immediately: leaving connected untouched here
			// let the button flash "connect" between the spinner stopping and
			// the status loop's next 2s poll picking up the new state.
			u.m.connected = err == nil
			// The failed state the hero draws: cleared on every new attempt and on
			// success, set only for a real failure (a cancel is not one).
			u.m.connFail = false
			u.m.connFailMsg = ""
			u.m.connFailDur = dur
			if err != nil && !errors.Is(err, context.Canceled) {
				u.m.connFail = true
				u.m.connFailMsg = err.Error()
			}
			// Refresh the status from disk too: the cached one predates this
			// connect, and its stale proxy_warn flashed the blocked banner for
			// a second even when this connect set the proxy fine.
			if st, lerr := loadState(); lerr == nil {
				u.m.status = st
			}
			if err != nil {
				if errors.Is(err, context.Canceled) {
					u.m.connected = false
					u.m.spin = 0
					u.addLog(tr("已取消连接"), false)
					u.invalidate()
					// The attempt may have started a core before it noticed the
					// cancellation: reap it and put the host proxy back, or the
					// next connect finds the mixed port taken.
					go func() {
						if dir, derr := coreDir(); derr == nil {
							core.KillStaleCores(core.CoreInDir(dir))
						}
						_ = runDisconnectCmd(context.Background(), options{mixedPort: core.DefaultMixedPort})
					}()
					return
				}
				u.addLog(err.Error(), true)
			} else {
				u.addLog("已连接", false)
				if te != "" && o.tunMode {
					u.addLog(tr("TUN 网卡创建失败，本次连接不会接管系统流量：")+te, true)
				}
				// A new session starts with a clean slate: any "proxy lost" note
				// from a previous run describes a session that no longer exists.
				u.m.proxyLost = false
				clearProxyLost()
				// No automatic pool refresh after connecting: the user decides
				// when to refresh via the button in the region picker.
				if u.m.openvpn {
					u.loadVPNGateCacheOnly()
				}
			}
			u.applyEndpoints(proto)
			u.invalidate()
		})
	}()
	u.invalidate()
}

func (u *natUI) connectStageHook(s string) {
	u.sync(func() {
		u.addLogStage(s)
		if u.m.page == pageLogs {
			u.invalidate()
		}
	})
}

// cancelConnect aborts an attempt that is still in flight. The pipeline notices
// its context and returns; the disconnect cleanup runs alongside it so a core
// that was already started does not outlive the cancelled attempt.
func (u *natUI) cancelConnect() {
	cancel := u.connectCancel
	if cancel == nil {
		return
	}
	u.connectCancel = nil
	cancel()
	u.m.cancelling = true
	u.addLog(tr("正在取消连接…"), false)
	u.invalidate()
	// Nothing else happens here on purpose. The pipeline returns at its next
	// checkpoint and connectAsync's completion owns the cleanup; running the
	// disconnect in parallel raced it — the pipeline could start its core right
	// after the cleanup finished, and the attempt then reported success minutes
	// after the user had cancelled.
}

func (u *natUI) doDisconnect() {
	// Not connecting: the button shows a busy "断开中" while working, so the
	// connect animation/label must not appear for a disconnect.
	u.stateEpoch.Add(1)
	u.m.working = true
	go func() {
		err := runDisconnectCmd(u.ctx, options{mixedPort: core.DefaultMixedPort})
		u.sync(func() {
			u.stateEpoch.Add(1)
			u.m.connecting = false
			u.m.working = false
			u.m.connected = false
			// The session this note described is over; leaving it behind would
			// make the next launch read a stale warning.
			u.m.proxyLost = false
			clearProxyLost()
			if err != nil {
				u.addLog(err.Error(), true)
			} else {
				u.addLog("已断开", false)
			}
			// Refresh from disk so the tiles/banner reflect the disconnect
			// immediately instead of on the next 2s poll.
			if st, lerr := loadState(); lerr == nil {
				u.m.status = st
			}
			u.invalidate()
		})
	}()
	u.invalidate()
}

// doSwitch swaps protocols on a live connection: disconnect, then reconnect
// with the new selection. The working flag keeps the button busy for the
// whole sequence; the elevated proxy daemon (when needed) makes both the
// restore and the re-set silent — no second UAC prompt.
func (u *natUI) doSwitch() {
	m := u.m
	if m.working || m.connecting {
		return
	}
	m.connecting = true
	m.working = true
	u.addLog("切换协议：断开当前连接并重连…", false)
	go func() {
		_ = runDisconnectCmd(u.ctx, options{mixedPort: core.DefaultMixedPort})
		u.sync(func() { u.connectAsync() })
	}()
	u.invalidate()
}

// reconnectForPreset re-renders the core config after a routing change. It is
// doSwitch without the "switching protocol" wording, because a preset change
// needs the same disconnect-then-connect sequence but is not a protocol change.
func (u *natUI) reconnectForPreset() {
	m := u.m
	if m.working || m.connecting {
		return
	}
	m.connecting = true
	m.working = true
	u.addLog(tr("分流预设已更改：断开当前连接并重连…"), false)
	go func() {
		_ = runDisconnectCmd(u.ctx, options{mixedPort: core.DefaultMixedPort})
		u.sync(func() { u.connectAsync() })
	}()
	u.invalidate()
}

func (u *natUI) doCore() {
	if u.m.coreBusy {
		return
	}
	if u.m.connected || u.m.working || u.m.connecting {
		u.addLog(tr("升级内核前请先断开连接"), true)
		return
	}
	dir, err := coreDir()
	if err != nil {
		u.addLog(err.Error(), true)
		return
	}
	u.m.coreBusy = true
	u.addLog(tr("检查内核更新…"), false)
	u.invalidate()
	go func() {
		oldVer, newVer, uerr := core.UpgradeBinary(u.ctx, dir, func(line string) {
			u.sync(func() { u.addLog(line, false) })
		})
		u.sync(func() {
			u.m.coreBusy = false
			switch {
			case uerr != nil:
				u.addLog(tr("内核升级失败: ")+uerr.Error(), true)
			case oldVer == newVer:
				u.addLog(trf("内核已是最新（%s）", orEmpty(newVer, tr("未知"))), false)
			default:
				u.addLog(trf("内核已升级：%s → %s", orEmpty(oldVer, tr("未知")), newVer), false)
			}
			u.refreshCoreCard(dir)
			u.invalidate()
		})
		if uerr == nil {
			// The binary may have been replaced at the same path: drop the
			// cached probe result and re-ask the new core what it supports.
			resetCoreCapabilityCache()
			go u.probeCore()
		}
	}()
}

// startGeoAutoUpdate runs the periodic ruleset refresh in the background.
//
// The check asks the publisher for its current revision with a HEAD request and
// only downloads when that differs from what is installed, so the usual launch
// pays two headers and nothing else. It is deliberately silent unless something
// changed: a log line every three days saying "no update" trains the user to
// ignore the panel, while a line saying "更新了 4.1 MB" tells them why the split
// got better.
//
// Ordering matters. The first pass waits for startup to settle — probing the
// core and checking for a client update already run then — and every later pass
// waits a full interval. A check that fails leaves the databases untouched and
// simply returns; the next interval tries again.
func (u *natUI) startGeoAutoUpdate() {
	if !geoDataReady() {
		// Bootstrap is the user's click (or the first 绕过大陆 selection). An
		// automatic 13 MB download on a fresh install would race that and
		// double-fetch; also there is nothing to keep fresh yet.
		return
	}
	go func() {
		// Parse the databases before anything else. A truncated geoip.metadb
		// passes the size check and then matches nothing, so the split keeps
		// "working" for domains while every mainland IP takes the exit — and the
		// country tile has nothing to show. Repairing it here (rather than
		// leaving it to the next manual 更新规则) is what makes a bad download
		// self-healing instead of a support ticket.
		dir, derr := coreDir()
		if derr == nil {
			validateGeoOnStart()
			if !geoIPTrusted.Load() {
				u.sync(func() { u.addLog(tr("规则数据损坏，正在自动修复…"), true) })
				if _, rerr := core.EnsureGeoDataFreshVia(u.ctx, dir, true, geoProxyAddr(), func(line string) {
					u.sync(func() { u.addLog(line, false) })
				}); rerr != nil {
					u.sync(func() {
						u.addLog(tr("规则自动修复失败，本次分流只用域名规则: ")+rerr.Error(), true)
						if errors.Is(rerr, core.ErrGeoNoRoute) {
							u.confirm(tr("规则数据下载失败"), tr(geoNeedConnectionHint))
						}
					})
				} else {
					validateGeoOnStart()
					if geoIPTrusted.Load() {
						u.sync(func() {
							u.addLog(tr("规则数据已修复"), false)
							if u.m.connected && !u.m.working && !u.m.connecting {
								u.reconnectForPreset()
							}
						})
					}
				}
			}
		}
		// Let the connect path and the other startup probes take the network
		// first. This is not on any user-visible critical path.
		select {
		case <-u.ctx.Done():
			return
		case <-time.After(2 * time.Minute):
		}
		for {
			dir, derr := coreDir()
			if derr != nil {
				return
			}
			if core.GeoAutoCheckDue(dir) {
				// Never swap the databases out from under a live session.
				//
				// mihomo loads geosite/geoip into memory (memconservative) and
				// keeps them for the life of the process; replacing the files
				// underneath it is what produced the "connected, then the data
				// plane blips and reconnects itself" report at 03:50 on 1.1.56 —
				// the refresh landed at 03:46 while the session was up. Checking
				// is free; the install waits for a moment when nothing is
				// reading them.
				busy := false
				u.sync(func() { busy = u.m.connected || u.m.working || u.m.connecting })
				if busy {
					u.sync(func() { u.addLog(tr("规则自动更新：会话进行中，本次只检查不替换"), false) })
				} else {
					changed, uerr := core.EnsureGeoDataFreshVia(u.ctx, dir, false, geoProxyAddr(), func(line string) {
						// Only the lines that mean "something happened" reach the
						// panel; the per-file progress lines would bury them.
						if strings.Contains(line, "完成") || strings.Contains(line, "已是最新") ||
							strings.Contains(line, "检查失败") {
							u.sync(func() { u.addLog(line, false) })
						}
					})
					if uerr != nil && u.ctx.Err() == nil {
						u.sync(func() {
							u.addLog(tr("规则自动更新失败，保留现有数据: ")+uerr.Error(), true)
							if errors.Is(uerr, core.ErrGeoNoRoute) {
								u.confirm(tr("规则数据下载失败"), tr(geoNeedConnectionHint))
							}
						})
					}
					if changed && u.ctx.Err() == nil {
						// A preset change only reaches the core on reconnect, and
						// the new ruleset is exactly what the split relies on.
						u.sync(func() {
							u.addLog(tr("分流规则已更新，重连后生效"), false)
						})
					}
				}
			}
			select {
			case <-u.ctx.Done():
				return
			case <-time.After(core.GeoAutoCheckInterval):
			}
		}
	}()
}

const coreLogMaxBytes = 20 << 20

// openCoreLog appends to core.log, rotating once it passes 20 MB. One previous
// file is kept as core.log.1. The panel is the live view; this is the evidence
// file that survives the panel's trim and the app's exit.
func openCoreLog(path string) *os.File {
	if path == "" {
		return nil
	}
	if fi, err := os.Stat(path); err == nil && fi.Size() > coreLogMaxBytes {
		_ = os.Remove(path + ".1")
		_ = os.Rename(path, path+".1")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil
	}
	return f
}

func (u *natUI) refreshCoreCard(dir string) {
	u.m.coreInstalled = false
	u.m.coreSize = 0
	if fi, err := os.Stat(core.CoreInDir(dir)); err == nil && !fi.IsDir() {
		u.m.coreInstalled = true
		u.m.coreSize = fi.Size()
	}
}

// ---------------------------------------------------------------------------
// Hit-testing input
// ---------------------------------------------------------------------------

func (u *natUI) hit(x, y int) (spot, bool) {
	for i := len(u.sp) - 1; i >= 0; i-- {
		s := u.sp[i]
		if x >= s.r.X && x < s.r.X+s.r.Width && y >= s.r.Y && y < s.r.Y+s.r.Height {
			return s, true
		}
	}
	return spot{}, false
}

// onKey routes a key-down to the modal when one is open. Esc / Enter are the two
// the dialog needs; everything else is left to onChar, which carries the actual
// characters. A page never consumes keys today, so a stray key while no modal is
// up is simply ignored rather than growing a second, unreachable handler.
func (u *natUI) onKey(k walk.Key) {
	if u.m.topOverlay() == nil {
		return
	}
	switch k {
	case walk.KeyEscape:
		u.overlayKey("escape", 0, false)
	case walk.KeyReturn:
		u.overlayKey("return", 0, false)
	case walk.KeyBack:
		u.overlayKey("backspace", 0, false)
	case walk.KeyDelete:
		u.overlayKey("backspace", 0, false)
	}
}

// onChar feeds one composed character into the modal's field. WM_CHAR already
// filtered control codes, so anything arriving here is text.
func (u *natUI) onChar(r rune) {
	if u.m.topOverlay() == nil {
		return
	}
	u.overlayKey("", r, false)
}

func (u *natUI) onDown(x, y int) {
	u.clickDebug(x, y)
	// A modal owns the entire client area: its own controls answer, and a click
	// outside the card is swallowed rather than reaching the page underneath.
	// This is what makes the self-drawn overlay behave like a real dialog.
	if u.m.topOverlay() != nil {
		if s, ok := u.hit(x, y); ok && s.enabled && strings.HasPrefix(s.id, "ov:") {
			u.overlayAction(s.id)
		}
		return
	}

	// The caption band belongs to the window, not to a page: the three buttons
	// act immediately, and empty space there moves the window.
	if u.inCaption(x, y) {
		if s, ok := u.hit(x, y); ok && s.enabled && strings.HasPrefix(s.id, "cap:") {
			if u.windowAction(s.id) {
				return
			}
		}
		u.startWindowDrag()
		return
	}
	// An open dropdown swallows the click: selecting one of its items lands on
	// the item's own spot, the header spot toggles it closed, and anywhere
	// else just dismisses the popup without activating what is underneath.
	if u.m.dropOpen != "" {
		if s, ok := u.hit(x, y); ok && s.enabled && u.dropSpotOpen(s.id) {
			u.action(s.id)
			return
		}
		u.m.dropOpen = ""
		u.invalidate()
		return
	}
	if s, ok := u.hit(x, y); ok && s.enabled {
		if s.id == "set:scrollbar" {
			u.beginScrollDrag(y)
			return
		}
		if s.id == "log:scrollbar" {
			u.beginLogDrag(y)
			return
		}
		if s.id == "about:scrollbar" {
			u.beginAboutDrag(y)
			return
		}
		if s.id == "map:pan" {
			u.beginMapDrag(x, y)
			return
		}
		u.action(s.id)
		return
	}
	// A disabled row still owns its clicks when it is one of the two exit
	// switches. Silence there reads as "the app is broken" rather than "this
	// combination is not allowed": the action handler explains why.
	if s, ok := u.hit(x, y); ok && !s.enabled && exitToggleID(s.id) {
		u.action(s.id)
	}
}

// clickDebug appends every press and its hit to %TEMP%\xh-click-debug.log when
// WARP_UI_DEBUG is set — a temporary aid for the visual harness.
func (u *natUI) clickDebug(x, y int) {
	if os.Getenv("WARP_UI_DEBUG") == "" {
		return
	}
	s, ok := u.hit(x, y)
	id := "<none>"
	if ok {
		id = s.id
	}
	u.debugLogf(fmt.Sprintf("down %d,%d -> %s (k=%.3f dw=%.1f dh=%.1f spots=%d)", x, y, id, u.k, u.dw, u.dh, len(u.sp)))
	// Dump the toolbar/manager regions so a harness click that lands on
	// "<none>" can be matched against the rect the painter actually published.
	for _, sp := range u.sp {
		if strings.HasPrefix(sp.id, "drop:") || strings.HasPrefix(sp.id, "sub") ||
			strings.HasPrefix(sp.id, "rescan") || strings.HasPrefix(sp.id, "nodesearch") {
			u.debugLogf(fmt.Sprintf("  %s rect=(%d,%d %dx%d)", sp.id, sp.r.X, sp.r.Y, sp.r.Width, sp.r.Height))
		}
	}
}

// debugLogf appends one line to the harness debug log (env-gated).
func (u *natUI) debugLogf(line string) {
	if os.Getenv("WARP_UI_DEBUG") == "" {
		return
	}
	f, err := os.OpenFile(filepath.Join(os.TempDir(), "xh-click-debug.log"),
		os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err == nil {
		_, _ = f.WriteString(time.Now().Format("15:04:05.000") + " " + line + "\r\n")
		_ = f.Close()
	}
}

// dropSpotOpen says whether a spot belongs to the currently open dropdown (its
// header or one of its items), so a click on it is handled rather than
// dismissing the popup.
func (u *natUI) dropSpotOpen(id string) bool {
	switch u.m.dropOpen {
	case "region":
		return id == "drop:region" || strings.HasPrefix(id, "pickregion:")
	case "vpnregion":
		return id == "drop:vpnregion" || strings.HasPrefix(id, "pickvpnregion:") ||
			strings.HasPrefix(id, "pickvpnscope:") ||
			strings.HasPrefix(id, "vpncountry:") || strings.HasPrefix(id, "pickvpnnode:") ||
			id == "vpnrefresh" || id == "vpnprobe"
	case "proto":
		return id == "drop:proto" || strings.HasPrefix(id, "proto:")
	case "homenode":
		return id == "drop:homenode" || strings.HasPrefix(id, "subpick:") ||
			id == "subauto" || id == "subnodes"
	case "family":
		return id == "drop:family" || strings.HasPrefix(id, "pickfamily:")
	case "preset":
		return id == "drop:preset" || strings.HasPrefix(id, "pickpreset:")
	case "capture":
		return id == "drop:capture" || strings.HasPrefix(id, "pickcapture:")
	case "rank":
		return id == "drop:rank" || strings.HasPrefix(id, "pickrank:")
	case "connmode":
		return id == "drop:connmode" || strings.HasPrefix(id, "connmode:")
	case "theme":
		return id == "drop:theme" || strings.HasPrefix(id, "theme:")
	case "lang":
		return id == "drop:lang" || strings.HasPrefix(id, "lang:")
	case "fontscale":
		return id == "drop:fontscale" || strings.HasPrefix(id, "fontscale:")
	case "addmenu":
		return id == "drop:addmenu" || id == "suburl" || id == "subsingle" ||
			id == "subclip" || id == "subfile" || id == "subqr" || id == "subrefresh"
	case "submgr":
		return id == "drop:submgr" || id == "submgr:import" ||
			strings.HasPrefix(id, "subswitch:") ||
			strings.HasPrefix(id, "subedit:") ||
			strings.HasPrefix(id, "subdel:")
	}
	return false
}

func (u *natUI) onMove(x, y int, b walk.MouseButton) {
	// Dragging a scrollbar owns the pointer until the button is released: walk
	// reports the held button on every move, so no MouseUp hook is needed.
	if u.logDrag {
		if b == 0 {
			u.logDrag = false
		} else {
			u.dragLogTo(y)
			return
		}
	}
	if u.scrollDrag {
		if b == 0 {
			u.scrollDrag = false
		} else {
			u.dragScrollTo(y)
			return
		}
	}
	if u.m.aboutDrag {
		if b == 0 {
			u.m.aboutDrag = false
		} else {
			u.dragAboutTo(y)
			return
		}
	}
	if u.m.mapDrag {
		if b == 0 {
			u.m.mapDrag = false
			// The drag used the coarse dot pitch; force one crisp rebuild now
			// that the pointer is up.
			u.mapSig = ""
			u.invalidate()
		} else {
			u.dragMapTo(x, y)
			return
		}
	}
	if s, ok := u.hit(x, y); ok {
		if u.m.hover != s.id {
			u.m.hover = s.id
			u.invalidate()
		}
		return
	}
	if u.m.hover != "" {
		u.m.hover = ""
		u.invalidate()
	}
}

// onWheel scrolls the active page: the settings column, or the node list. The
// row count is whatever the last paint managed to fit, so the wheel can never
// scroll past the end; it only acts below the header band.
func (u *natUI) onWheel(x, y int, b walk.MouseButton) {
	delta := walk.MouseWheelEventDelta(b)
	if delta == 0 || y < u.sy(shellBodyY) {
		return
	}
	// An open VPN Gate country popup scrolls its own list: the pool can expose
	// dozens of countries, more than fit between the field and the frame.
	if u.m.dropOpen == "vpnregion" {
		max := len(u.vpnPopupRows()) - vpnRegionPopupRows
		if max < 0 {
			max = 0
		}
		u.m.vpnScroll -= delta / 40
		if u.m.vpnScroll < 0 {
			u.m.vpnScroll = 0
		}
		if u.m.vpnScroll > max {
			u.m.vpnScroll = max
		}
		u.invalidate()
		return
	}
	// The Psiphon region popup scrolls its own list: the live egress set can
	// expose far more countries than fit between the field and the frame.
	if u.m.dropOpen == "region" {
		max := 1 + len(currentPsiphonRegions()) - regionPopupRows
		if max < 0 {
			max = 0
		}
		u.m.regionScroll -= delta / 40
		if u.m.regionScroll < 0 {
			u.m.regionScroll = 0
		}
		if u.m.regionScroll > max {
			u.m.regionScroll = max
		}
		u.invalidate()
		return
	}
	// The home node dropdown scrolls its own latency-sorted list when it is
	// taller than the rows that fit between the pill and the frame.
	if u.m.dropOpen == "homenode" {
		max := len(u.homeNodeRows()) - u.homeNodeVisible()
		if max < 0 {
			max = 0
		}
		u.m.homeNodeScroll -= delta / 40
		if u.m.homeNodeScroll < 0 {
			u.m.homeNodeScroll = 0
		}
		if u.m.homeNodeScroll > max {
			u.m.homeNodeScroll = max
		}
		u.invalidate()
		return
	}
	// The subscription manager scrolls its own source list when there are more
	// sources than the fixed-height popup can show.
	if u.m.dropOpen == "submgr" {
		max := len(u.m.set.SubSources) - subMgrMaxRows
		if max < 0 {
			max = 0
		}
		u.m.subMgrScroll -= delta / 40
		if u.m.subMgrScroll < 0 {
			u.m.subMgrScroll = 0
		}
		if u.m.subMgrScroll > max {
			u.m.subMgrScroll = max
		}
		u.invalidate()
		return
	}
	if u.m.page == pageLogs && u.m.logTab == "run" {
		rows := u.m.logVisibleRows
		if rows < 1 {
			rows = 1
		}
		max := len(u.m.logs) - rows
		if max < 0 {
			max = 0
		}
		// logScroll counts UP from the newest line (0 = follow the live bottom),
		// the opposite of the top-down offsets the other pages use, so the wheel
		// sign is flipped here: wheel down heads toward the newest, wheel up
		// toward older history.
		u.m.logScroll += delta / 40
		if u.m.logScroll < 0 {
			u.m.logScroll = 0
		}
		if u.m.logScroll > max {
			u.m.logScroll = max
		}
		u.invalidate()
		return
	}
	if u.m.page == pageSettings {
		u.m.setScroll -= delta / 2
		u.clampSetScroll()
		u.invalidate()
		return
	}
	if u.m.page == pageAbout {
		// Wheel STEP, not a raw pixel delta. aboutScroll used delta/40 ~= 3px per
		// notch, i.e. twenty times slower than the settings page's delta/2 —
		// "滚好几圈只移动一点". One notch now moves one row (or a fifth of the
		// page, whichever is larger), which is what every other scroll view in
		// this client does and what Windows itself does.
		u.m.aboutScroll -= u.wheelStep(delta, aboutRowH)
		if u.m.aboutScroll < 0 {
			u.m.aboutScroll = 0
		}
		if u.m.aboutScroll > u.m.aboutMax {
			u.m.aboutScroll = u.m.aboutMax
		}
		u.invalidate()
		return
	}
	if u.m.page != pageNodes || y < u.sy(shellBodyY) {
		return
	}
	// Both modes now render one row table; paintModeTable publishes the visible
	// row count and the largest scroll offset for whichever mode is active.
	if u.m.subVisibleRows == 0 {
		return
	}
	u.m.scroll -= delta / 40
	if u.m.scroll < 0 {
		u.m.scroll = 0
	}
	if u.m.scroll > u.m.subMaxScroll {
		u.m.scroll = u.m.subMaxScroll
	}
	u.invalidate()
}

// wheelStep converts a raw wheel delta into a scroll distance in design units:
// one notch is at least one row and at least a fifth of the viewport, so a page
// with tall rows still moves visibly and a page with short rows does not fly.
func (u *natUI) wheelStep(delta int, rowH float64) int {
	notches := float64(delta) / 120.0
	if notches < 0 {
		notches = -notches
	}
	step := math.Max(rowH, u.bodyH()/5)
	px := notches * step * 3 // ~3 rows per notch, the Windows default
	if px < 1 {
		px = 1
	}
	if delta < 0 {
		return -int(math.Round(px))
	}
	return int(math.Round(px))
}

// ---------------------------------------------------------------------------
// Painting
// ---------------------------------------------------------------------------

// paintPanics counts recovered paint panics: a broken frame must not flood the
// log at sixteen repaints a second.
var paintPanics int

func (u *natUI) paint(c *walk.Canvas, _ walk.Rectangle) (err error) {
	paintStart := time.Now()
	u.sweepBrushes()
	// Registered first so it runs last: the frame is counted even when a panic
	// unwinds through the recover below, which is exactly the frame worth
	// counting.
	defer func() { u.recordFrame(time.Since(paintStart)) }()
	// Hit regions are rebuilt every frame. Publishing a half-built map was
	// fatal: the old code cleared u.sp first, so any panic or early return left
	// a black window with ZERO clickable spots — "全黑后怎么点都没反应" was
	// permanent. Build into a scratch slice and publish only a complete frame.
	prevSpots := u.sp
	u.sp = make([]spot, 0, len(prevSpots))
	frameOK := false
	defer func() {
		if rec := recover(); rec != nil {
			// Test hook: an offscreen renderer needs the stack, not a swallowed
			// panic. Never set in a shipped run.
			if os.Getenv("XEHN_RENDER") != "" {
				panic(rec)
			}
			paintPanics++
			if paintPanics <= 3 {
				u.appendLog(fmt.Sprintf("界面绘制异常（已跳过该帧）: %v", rec), 2, false, false)
			}
			err = nil
		}
		if !frameOK {
			u.sp = prevSpots
			// Ask for one more frame, but never spin forever on a permanent bug.
			if paintPanics <= 12 {
				u.sync(func() { u.invalidate() })
			}
		}
	}()
	// b is the rectangle this frame must cover. Normally it is the form's client
	// area; the offscreen renderer (gui_render_test.go) has no form, so the
	// surface it was told to paint into is used instead. Reading through the
	// nil pointer here panicked, the deferred recover swallowed it, and every
	// offscreen frame came out pure black — which is how "I can't see the bug"
	// turned into shipping it twice.
	var b walk.Rectangle
	if u.mw != nil {
		b = u.mw.ClientBoundsPixels()
	} else {
		b = walk.Rectangle{Width: u.surfaceW, Height: u.surfaceH}
	}
	// The surface this paint owns is the WIDGET's, not the form's. They differ
	// for exactly one moment — right after stripCaptionBar removes WS_CAPTION
	// the client area grows and the widget is re-fitted on the next
	// SizeChanged — and painting to the form's rectangle during that gap left
	// the bottom strip unpainted, showing the window class's white brush as a
	// white band under both themes ("底部一条白边"). The sidebar's version line
	// is positioned from u.dh, so the same short height pushed it off-screen,
	// which is why "侧栏底部没有版本号" and the white band always appeared
	// together.
	if u.cw != nil {
		// Take the widget's own rectangle as the surface, and only ever GROW it
		// (together with walk's intermediate clientComposite parent) to the
		// form's client area — never shrink.
		wb := u.cw.BoundsPixels()
		if w, h := u.clientSizeNow(); w > 10 && h > 10 {
			if sw, sh := u.syncSurfaceHost(w, h, true); sw > 10 && sh > 10 {
				wb = walk.Rectangle{X: 0, Y: 0, Width: sw, Height: sh}
			}
		}
		if wb.Width > 10 && wb.Height > 10 {
			b = wb
		}
	}
	pxW := b.Width
	if pxW < 10 {
		pxW = 1080
	}
	// The design grid is 1080 wide and (700 + caption) tall; the display scales
	// it, and every widget converts through u.r/u.s.
	pxH := b.Height
	if pxH < 10 {
		pxH = 700 + capH
	}
	// Adaptive engine: k is the display DPI alone, so a logical pixel is a
	// physical pixel at 100% and twice that at 200%. dw/dh are the logical
	// client size the breakpoints lay out against; nothing letterboxes.
	dpi := c.DPI()
	if dpi <= 0 {
		dpi = 96
	}
	// The offscreen renderer has no monitor to ask, and a compatible DC reports
	// the desktop's DPI — not the 200% the frame is meant to represent. Without
	// this override the frame was laid out at k=1 and only covered the top-left
	// 1080x700 of a 2050x1146 surface (which looked like "half black").
	if u.forceDPI > 0 {
		dpi = u.forceDPI
	}
	u.k = float64(dpi) / 96.0
	u.ox = 0
	u.oy = 0
	// The page-transition offset is transient: clear it before the wallpaper and
	// sidebar paint so only paintShell's page body ever moves.
	u.ax, u.ay = 0, 0
	u.winW = float64(pxW) / u.k
	u.surfaceW, u.surfaceH = pxW, pxH
	u.dw = u.winW
	u.dh = float64(pxH)/u.k - capH
	// Type follows the DISPLAY, never the window. The old code shrank k by
	// dh/700 whenever the window was shorter than the 700-tall design grid, so
	// on a 200% screen with a window that could not open 1400 physical pixels
	// tall the whole UI — fonts included — was drawn at ~77%. That is the
	// "缩放了 200% 字体还是很小" report: shrinking the WINDOW must never shrink
	// the type. Pages adapt (their heights come from u.dh), type does not.
	if u.dh < 200 {
		u.dh = 200
	}
	u.scaleFonts(1)
	if diagFile != "" {
		u.span("预备", paintStart)
	}

	// The wallpaper covers the whole client area, and its own fallback path
	// opens with the very same solid fill — so painting the window colour first
	// was a second full-surface fill per frame (measured 3.4ms of a 14ms
	// budget) over pixels that were overwritten microseconds later. It is kept
	// only for the case where no wallpaper could be produced at all.
	// Use the sanitised size: a 0x0 client bounds rectangle can be valid during
	// a DPI/resize transition and must not abort the whole frame.
	if !u.paintWallpaper(c, pxW, pxH) {
		if bg := u.fillBrush(th.window); bg != nil {
			if ferr := c.FillRectanglePixels(bg, walk.Rectangle{X: 0, Y: 0, Width: pxW, Height: pxH}); ferr != nil && paintPanics == 0 {
				u.appendLog("背景绘制失败（已继续绘制界面）: "+ferr.Error(), 2, false, false)
			}
		}
	}
	tWall := time.Now()
	u.paintShell(c)
	// The modal, if any, is the last thing drawn: one extra pass over the
	// page, and it is the only way a prompt can share this window's palette.
	u.paintOverlay(c)
	// Last-resort band killer. Everything above paints to a rectangle it believes
	// is the surface; if that belief is ever short — a caption strip that has not
	// been processed yet, a DPI change mid-frame, a widget clamped by the OS — the
	// remainder shows whatever the window class brush is (white). Filling the
	// rest of the REAL widget with the canvas colour makes that physically
	// impossible, at the cost of one rectangle fill that is a no-op in the normal
	// case (zero height).
	u.fillUnderflow(c, pxW, pxH)
	if diagFile != "" {
		u.beginSpanFrame()
		// 总 − 页面 is the wallpaper, so the pair covers the whole frame without
		// a third label that would just restate one of them.
		u.span("页面", tWall)
		u.span("总", paintStart)
	}
	frameOK = true
	return nil
}

// measure returns the pixel width of s in f. The result is memoised per
// (font, string): walk's MeasureTextPixels runs the whole string through a
// metafile per call, and the paint path measures the same dozen labels every
// frame. Fonts are recreated when the scale changes, so a stale entry can only
// ever be hit by a font that still exists.
func (u *natUI) measure(c *walk.Canvas, s string, f *walk.Font) int {
	if diagFile != "" {
		defer u.span("测量", time.Now())
	}
	key := measureKey{f: f, s: s}
	u.measureMu.Lock()
	if w, ok := u.measureCache[key]; ok {
		u.measureMu.Unlock()
		return w
	}
	u.measureMu.Unlock()
	// TextCalcRect (DT_CALCRECT) is required: walk's MeasureTextPixels draws into
	// a metafile without it, so DrawTextEx leaves the rect at the proposed width
	// (10000) instead of shrinking it to the text. Without the flag every
	// measured width came back 10000, throwing centred brand text off-screen.
	b, _, _ := c.MeasureTextPixels(s, f, walk.Rectangle{X: 0, Y: 0, Width: 10000, Height: 200}, walk.TextSingleLine|walk.TextNoPrefix|walk.TextCalcRect)
	u.measureMu.Lock()
	if u.measureCache == nil || len(u.measureCache) > 1024 {
		u.measureCache = make(map[measureKey]int, 128)
	}
	u.measureCache[key] = b.Width
	u.measureMu.Unlock()
	return b.Width
}

// measureKey identifies a memoised text measurement.
type measureKey struct {
	f *walk.Font
	s string
}

// speedText formats a bytes/sec rate for the traffic card.
func speedText(bps int64) string {
	switch {
	case bps >= 1<<20:
		return fmt.Sprintf("%.1f MB/s", float64(bps)/(1<<20))
	case bps >= 1<<10:
		return fmt.Sprintf("%.1f KB/s", float64(bps)/(1<<10))
	default:
		return fmt.Sprintf("%d B/s", bps)
	}
}

// fetchLocalProbe asks a geo endpoint directly (no tunnel) for the machine's
// public IP and where it sits, so the home tiles have a country to show before
// the first connect. Sources in order: Cloudflare meta, then ip-api (its plain
// HTTP endpoint answers where CF's TLS one is unreachable). Each source is
// tried direct AND through the WinINET system proxy, because on exactly the
// networks this client exists for direct egress is what is broken — while the
// user's other tooling already talks through a local proxy.
func fetchLocalProbe() (ip, cc, city string, err error) {
	var lastErr error
	for _, url := range []string{
		"https://speed.cloudflare.com/meta",
		"http://ip-api.com/json/?fields=query,countryCode,country,city&lang=zh-CN",
	} {
		for _, client := range localProbeClients() {
			var r struct {
				// cloudflare meta
				ClientIP string `json:"clientIp"`
				Country  string `json:"country"`
				City     string `json:"city"`
				Colo     struct {
					City string `json:"city"`
				} `json:"colo"`
				// ip-api
				Query       string `json:"query"`
				CountryCode string `json:"countryCode"`
			}
			req, err := http.NewRequest(http.MethodGet, url, nil)
			if err != nil {
				lastErr = err
				continue
			}
			// Same as fetchMeta: /meta answers 403 (or {}) without a Referer,
			// so the CF source in this idle probe was always dead and the tile
			// only ever got its country from the ip-api fallback.
			if strings.HasPrefix(url, "https://speed.cloudflare.com") {
				req.Header.Set("Referer", metaReferer)
			}
			resp, err := client.Do(req)
			if err != nil {
				lastErr = err
				continue
			}
			body := make([]byte, 8192)
			n, _ := resp.Body.Read(body)
			resp.Body.Close()
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				lastErr = fmt.Errorf("local probe: HTTP %d", resp.StatusCode)
				continue
			}
			if err := json.Unmarshal(body[:n], &r); err != nil {
				lastErr = err
				continue
			}
			ip, cc := r.ClientIP, r.Country
			if ip == "" {
				ip, cc = r.Query, r.CountryCode
			}
			if r.City == "" {
				r.City = r.Colo.City
			}
			if ip == "" {
				lastErr = fmt.Errorf("local probe: no ip in reply")
				continue
			}
			return strings.TrimSpace(ip), cc, r.City, nil
		}
	}
	return "", "", "", lastErr
}

// localProbeClients is the transport set for the idle-state geo probe: direct
// (with env-proxy support) plus the WinINET system proxy when one is enabled.
// Probe transports are cached per proxy URL. Building a fresh http.Transport on
// every poll leaked one connection pool every 2 seconds: the old transport's
// idle connections and its reader goroutines are never collected, which showed
// up as ~45 handles and ~2.5MB per minute of working set while connected —
// the "memory keeps climbing" report. A cached client also reuses the TCP+TLS
// connection, so the probe itself gets cheaper.
var (
	probeClientMu sync.Mutex
	probeClients  = map[string]*http.Client{}
)

func probeClientFor(proxyURL string) *http.Client {
	probeClientMu.Lock()
	defer probeClientMu.Unlock()
	if c, ok := probeClients[proxyURL]; ok {
		return c
	}
	t := &http.Transport{Proxy: http.ProxyFromEnvironment}
	if proxyURL != "" {
		if pu, err := url.Parse(proxyURL); err == nil {
			t.Proxy = http.ProxyURL(pu)
		}
	}
	c := &http.Client{Timeout: 6 * time.Second, Transport: t}
	probeClients[proxyURL] = c
	return c
}

func localProbeClients() []*http.Client {
	clients := []*http.Client{probeClientFor("")}
	k, err := registry.OpenKey(registry.CURRENT_USER,
		`Software\Microsoft\Windows\CurrentVersion\Internet Settings`, registry.QUERY_VALUE)
	if err == nil {
		defer k.Close()
		en, _, _ := k.GetIntegerValue("ProxyEnable")
		srv, _, _ := k.GetStringValue("ProxyServer")
		if en == 1 && srv != "" {
			if !strings.Contains(srv, "://") {
				srv = "http://" + srv
			}
			clients = append(clients, probeClientFor(srv))
		}
	}
	return clients
}

// directLatency times a plain TCP handshake: the idle-state stand-in for the
// tunnel delay the status loop measures through mihomo. AliDNS first (it
// answers where international anycast is filtered), then 1.1.1.1.
//
// It must NOT probe 223.5.5.5:443. That address is what dnsGuardDoHBlockRules
// REJECTs so a browser cannot silently upgrade the host resolver to DoH — and
// "idle" includes the whole window between clicking connect and the tunnel
// verifying, because st.Connected stays false until then. The result was our
// own status probe hitting our own block rule: `198.18.0.1 --> 223.5.5.5:443
// ... using REJECT` once every two seconds for the length of every TUN
// connect (measured 1.1.61: 14:04:33, :35, :37, :39, :41), then stopping the
// moment the session went live. The secondary address is the same anycast
// service, is already allowed DIRECT for our own DoH, and is not on the block
// list, so the probe measures something instead of arguing with a firewall.
func directLatency() int64 {
	for _, addr := range []string{"223.6.6.6:443", "1.1.1.1:443"} {
		start := time.Now()
		conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			continue
		}
		_ = conn.Close()
		return time.Since(start).Milliseconds()
	}
	return 0
}

// localLanIP returns the machine's LAN address (UDP connect does not send a
// packet, it just resolves the outbound route).
// virtualAdapterMarkers are name fragments of adapters that exist only inside
// this machine: Docker/WSL/Hyper-V vEthernet, VMware, VirtualBox, VPN taps. A
// phone on the same Wi-Fi cannot route to any of them, so picking one makes
// "LAN sharing" look broken while the port really is listening on 0.0.0.0.
var virtualAdapterMarkers = []string{
	"vethernet", "virtual", "vmware", "virtualbox", "hyper-v", "docker",
	"wsl", "loopback", "tap-", "tun", "tailscale", "zerotier", "wireguard",
	"clash", "mihomo", "npcap", "vpn", "teredo", "isatap", "6to4",
}

func isVirtualAdapterName(name string) bool {
	low := strings.ToLower(name)
	for _, m := range virtualAdapterMarkers {
		if strings.Contains(low, m) {
			return true
		}
	}
	return false
}

// lanScore ranks an IPv4 address as "what another device on this network should
// dial". 192.168/16 is the home-router default and wins; 10/8 is the corporate
// equivalent; 172.16/12 is deliberately last because Docker and WSL both live
// there and a stale container network otherwise wins over the real adapter.
func lanScore(ip net.IP) int {
	ip4 := ip.To4()
	if ip4 == nil {
		return -1
	}
	switch {
	case ip4[0] == 192 && ip4[1] == 168:
		return 100
	case ip4[0] == 10:
		return 90
	case ip4[0] == 172 && ip4[1] >= 16 && ip4[1] <= 31:
		return 10
	case ip4[0] == 169 && ip4[1] == 254:
		return -1 // APIPA: no DHCP lease, useless
	default:
		return 50
	}
}

// localLanIP returns the address other devices on the same network should use.
//
// The UDP-dial trick alone is not enough: with Docker, WSL or Hyper-V installed
// the kernel may answer with a vEthernet address (172.17.x.x) that no phone can
// reach. That is exactly how "the port is listening but the phone cannot
// connect" happens, and it also put a 172.x address on the home page where the
// user expects their real 192.168.x one.
func localLanIP() string {
	best, bestScore := "", -1
	if ifaces, err := net.Interfaces(); err == nil {
		for _, ifi := range ifaces {
			if ifi.Flags&net.FlagUp == 0 || ifi.Flags&net.FlagLoopback != 0 {
				continue
			}
			if isVirtualAdapterName(ifi.Name) {
				continue
			}
			addrs, aerr := ifi.Addrs()
			if aerr != nil {
				continue
			}
			for _, a := range addrs {
				ipn, ok := a.(*net.IPNet)
				if !ok || !ipn.IP.IsGlobalUnicast() || ipn.IP.IsLinkLocalUnicast() {
					continue
				}
				if s := lanScore(ipn.IP); s > bestScore {
					best, bestScore = ipn.IP.To4().String(), s
				}
			}
		}
	}
	if best != "" {
		return best
	}
	// No physical adapter answered: fall back to whatever route the kernel
	// would take, so a machine with only a virtual adapter still shows
	// something rather than an empty tile.
	conn, err := net.DialTimeout("udp", "8.8.8.8:80", time.Second)
	if err != nil {
		return ""
	}
	defer conn.Close()
	if addr, ok := conn.LocalAddr().(*net.UDPAddr); ok {
		return addr.IP.String()
	}
	return ""
}

// displayIP is what the home IP tile shows: the tunnel's exit once connected,
// the machine's own LAN address before that. While connected an empty exit IP
// must stay empty rather than fall back to the LAN address - showing the
// machine's own IP on a live tunnel is worse than showing a pending dash.
func (u *natUI) displayIP() string {
	if u.m.connected {
		return strings.TrimSpace(u.m.status.ExitIP)
	}
	if u.m.localLan != "" {
		return u.m.localLan
	}
	return u.m.localIP
}

// osRegionCC is the two-letter country of the Windows region setting, used as
// the flag's fallback while idle: the public-IP probe needs a round trip, and a
// card that shows a globe and a dash for the first seconds of every launch
// looks broken next to one that already knows the machine is in CN.
var (
	regionOnce sync.Once
	regionCC   string
)

// displayGeo is the country/city pair under the IP: exit geo when connected,
// the machine's public-IP geo while idle. An OpenVPN session prefers the relay
// node's own country over the stored one: the node is what the user picked and
// what the exit IP belongs to, while the stored geo can still name the WARP
// carrier until the next probe corrects it.
func (u *natUI) displayGeo() (cc, city string) {
	if u.m.connected {
		if u.m.status.OpenVPNMode && u.m.status.OpenVPNNode != nil {
			if ncc := strings.ToUpper(strings.TrimSpace(u.m.status.OpenVPNNode.CountryShort)); ncc != "" {
				return ncc, u.m.status.NodeCity
			}
		}
		if c := u.m.status.Country; c != "" {
			return c, u.m.status.NodeCity
		}
		// Subscription mode: the exit is frequently a Cloudflare anycast
		// address (104.28.x.x), and every country source can fail at once —
		// cdn-cgi/trace is not reachable through that node, ipify/ip-api are
		// blocked. The imported node already advertises its own country code
		// (🇭🇰 HK-trojan 3 → HK); showing that beats a "—" tile on a session
		// that is plainly working.
		if u.m.set.ConnMode == "subscription" && u.m.status.Endpoint != "" {
			for i := range u.m.set.CustomProxies {
				p := &u.m.set.CustomProxies[i]
				if p.Name == u.m.status.Endpoint {
					if pcc := strings.ToUpper(strings.TrimSpace(p.CC)); pcc != "" {
						return pcc, u.m.status.NodeCity
					}
					break
				}
			}
		}
		return "", u.m.status.NodeCity
	}
	return u.m.localCC, u.m.localCity
}

// drawFlag paints a small flag chip for an ISO alpha-2 code with plain canvas
// fills: stripes and a glyph approximate every flag traffic can realistically
// exit through; unknown codes get a neutral chip with the code itself.
func (u *natUI) drawFlag(c *walk.Canvas, x, y, w, h float64, cc string) {
	if cc == "" {
		return
	}
	white := rx(255, 255, 255)
	stripes := func(cols ...walk.Color) { // horizontal bands
		sh := h / float64(len(cols))
		for i, col := range cols {
			u.fillRect(c, col, u.r(x, y+float64(i)*sh, w, sh+0.5))
		}
	}
	vstripes := func(cols ...walk.Color) { // vertical bands
		sw := w / float64(len(cols))
		for i, col := range cols {
			u.fillRect(c, col, u.r(x+float64(i)*sw, y, sw+0.5, h))
		}
	}
	disc := func(col walk.Color, dx, dy, dw, dh float64) {
		if b := u.fillBrush(col); b != nil {
			_ = c.FillEllipsePixels(b, u.r(x+dx*w, y+dy*h, dw*w, dh*h))
		}
	}
	star := func(col walk.Color, fx float64) {
		u.textC(c, "★", u.f.f8, col, u.r(x+fx*w, y+2, w*0.45, h-4))
	}
	// starAt draws a five-pointed star as a body disc plus five thick rays.
	// A ★ glyph at this size is a smudge, and GDI+ here has no polygon fill, so
	// this is the smallest shape that still reads as "star" on a 40px flag —
	// which is what the PRC flag needs five of, not one.
	starAt := func(col walk.Color, cx, cy, r float64) {
		u.circleFill(c, col, cx, cy, r*0.40)
		for i := 0; i < 5; i++ {
			ang := -math.Pi/2 + float64(i)*2*math.Pi/5
			cs, sn := math.Cos(ang), math.Sin(ang)
			u.thickLine(c, col, cx+cs*r*0.30, cy+sn*r*0.30, cx+cs*r, cy+sn*r, r*0.45)
		}
	}
	switch cc {
	case "CN":
		// 五星红旗: one large star and four small ones on the arc that points at
		// it, in the flag's own 30x20 unit grid.
		u.fillRect(c, rx(238, 28, 37), u.r(x, y, w, h))
		u64 := w / 30
		yellow := rx(255, 222, 0)
		starAt(yellow, x+5*u64, y+5*u64, 3*u64)
		for _, p := range [][2]float64{{10, 2}, {12, 4}, {12, 7}, {10, 9}} {
			starAt(yellow, x+p[0]*u64, y+p[1]*u64, 1.1*u64)
		}
	case "SG":
		stripes(rx(239, 51, 64), white)
		star(rx(255, 222, 0), 0.05)
	case "US":
		for i := 0; i < 7; i++ {
			col := rx(178, 34, 52)
			if i%2 == 1 {
				col = white
			}
			u.fillRect(c, col, u.r(x, y+float64(i)*h/7, w, h/7+0.5))
		}
		u.fillRect(c, rx(60, 59, 110), u.r(x, y, w*0.42, h*0.55))
	case "JP":
		u.fillRect(c, white, u.r(x, y, w, h))
		disc(rx(188, 0, 45), 0.26, 0.22, 0.44, 0.56)
	case "DE":
		stripes(rx(0, 0, 0), rx(221, 0, 0), rx(255, 206, 0))
	case "FR":
		vstripes(rx(0, 35, 149), white, rx(237, 41, 57))
	case "IT":
		vstripes(rx(0, 146, 70), white, rx(206, 43, 55))
	case "NL":
		stripes(rx(174, 28, 40), white, rx(33, 70, 139))
	case "RU":
		stripes(white, rx(0, 57, 166), rx(213, 43, 30))
	case "GB":
		u.fillRect(c, rx(1, 33, 105), u.r(x, y, w, h))
		u.fillRect(c, white, u.r(x, y+h*0.4, w, h*0.2))
		u.fillRect(c, white, u.r(x+w*0.4, y, w*0.2, h))
		u.fillRect(c, rx(200, 16, 46), u.r(x, y+h*0.44, w, h*0.12))
		u.fillRect(c, rx(200, 16, 46), u.r(x+w*0.44, y, w*0.12, h))
	case "KR":
		u.fillRect(c, white, u.r(x, y, w, h))
		disc(rx(205, 46, 58), 0.25, 0.28, 0.34, 0.34)
		disc(rx(0, 71, 160), 0.25, 0.42, 0.34, 0.34)
	case "HK":
		u.fillRect(c, rx(222, 41, 16), u.r(x, y, w, h))
		star(white, 0.28)
	case "TW":
		u.fillRect(c, rx(254, 0, 0), u.r(x, y, w, h))
		u.fillRect(c, rx(0, 0, 149), u.r(x, y, w*0.5, h*0.5))
		star(white, 0.05)
	case "IN":
		stripes(rx(255, 153, 51), white, rx(19, 136, 8))
		disc(rx(0, 0, 128), 0.35, 0.3, 0.3, 0.4)
	case "BR":
		u.fillRect(c, rx(0, 156, 59), u.r(x, y, w, h))
		disc(rx(255, 223, 0), 0.15, 0.15, 0.7, 0.7)
		disc(rx(0, 39, 118), 0.3, 0.32, 0.4, 0.36)
	case "CA":
		u.fillRect(c, white, u.r(x, y, w, h))
		u.fillRect(c, rx(216, 6, 33), u.r(x, y, w*0.25, h))
		u.fillRect(c, rx(216, 6, 33), u.r(x+w*0.75, y, w*0.25, h))
		star(rx(216, 6, 33), 0.3)
	case "SE":
		u.fillRect(c, rx(0, 106, 167), u.r(x, y, w, h))
		u.fillRect(c, rx(252, 204, 2), u.r(x+w*0.25, y, w*0.14, h))
		u.fillRect(c, rx(252, 204, 2), u.r(x, y+h*0.42, w, h*0.16))
	case "CH":
		u.fillRect(c, rx(218, 41, 28), u.r(x, y, w, h))
		u.fillRect(c, white, u.r(x+w*0.42, y+h*0.15, w*0.16, h*0.7))
		u.fillRect(c, white, u.r(x+w*0.15, y+h*0.42, w*0.7, h*0.16))
	case "ES":
		u.fillRect(c, rx(170, 21, 27), u.r(x, y, w, h*0.25))
		u.fillRect(c, rx(241, 191, 0), u.r(x, y+h*0.25, w, h*0.5))
		u.fillRect(c, rx(170, 21, 27), u.r(x, y+h*0.75, w, h*0.25))
	case "MX":
		vstripes(rx(0, 104, 71), white, rx(206, 17, 38))
	case "VN":
		u.fillRect(c, rx(218, 37, 29), u.r(x, y, w, h))
		star(rx(255, 205, 0), 0.28)
	case "TH":
		u.fillRect(c, rx(165, 25, 49), u.r(x, y, w, h*0.15))
		u.fillRect(c, white, u.r(x, y+h*0.15, w, h*0.15))
		u.fillRect(c, rx(45, 42, 74), u.r(x, y+h*0.3, w, h*0.4))
		u.fillRect(c, white, u.r(x, y+h*0.7, w, h*0.15))
		u.fillRect(c, rx(165, 25, 49), u.r(x, y+h*0.85, w, h*0.15))
	case "AE":
		u.fillRect(c, rx(0, 129, 63), u.r(x, y, w, h))
		u.fillRect(c, white, u.r(x+w*0.25, y+h/3, w*0.75, h/3+0.5))
		u.fillRect(c, rx(0, 0, 0), u.r(x+w*0.25, y+2*h/3, w*0.75, h/3+0.5))
		u.fillRect(c, rx(239, 51, 64), u.r(x, y, w*0.25, h))
	case "TR":
		u.fillRect(c, rx(227, 10, 23), u.r(x, y, w, h))
		disc(white, 0.15, 0.25, 0.3, 0.5)
		disc(rx(227, 10, 23), 0.22, 0.28, 0.3, 0.44)
		star(white, 0.5)
	case "AU", "NZ":
		u.fillRect(c, rx(1, 33, 105), u.r(x, y, w, h))
		u.fillRect(c, white, u.r(x, y+h*0.18, w*0.45, h*0.14))
		u.fillRect(c, white, u.r(x+w*0.16, y, w*0.14, h*0.55))
		u.fillRect(c, rx(200, 16, 46), u.r(x+w*0.19, y, w*0.08, h*0.55))
		u.fillRect(c, rx(200, 16, 46), u.r(x, y+h*0.21, w*0.45, h*0.08))
		if cc == "AU" {
			star(white, 0.55)
		} else {
			star(rx(200, 16, 46), 0.55)
		}
	case "ID":
		u.fillRect(c, rx(206, 17, 38), u.r(x, y, w, h*0.5))
		u.fillRect(c, white, u.r(x, y+h*0.5, w, h*0.5))
	case "MY":
		for i := 0; i < 7; i++ {
			col := rx(255, 0, 0)
			if i%2 == 1 {
				col = white
			}
			u.fillRect(c, col, u.r(x, y+float64(i)*h/7, w, h/7+0.5))
		}
		u.fillRect(c, rx(1, 0, 102), u.r(x, y, w*0.4, h*0.55))
		star(rx(255, 222, 0), 0.02)
	case "PH":
		u.fillRect(c, rx(0, 56, 168), u.r(x, y, w, h*0.5))
		u.fillRect(c, rx(206, 17, 38), u.r(x, y+h*0.5, w, h*0.5))
		disc(white, 0.05, 0.3, 0.35, 0.4)
	default:
		u.fillRound(c, th.chip, u.r(x, y, w, h), 2)
		u.textC(c, cc, u.f.f8, th.dim, u.r(x, y, w, h))
	}
	u.strokeRound(c, th.line, u.r(x, y, w, h), 2)
}

// ---------------------------------------------------------------------------
// Formatting helpers
// ---------------------------------------------------------------------------

// parseCoreLine maps one mihomo logfmt line (time="..." level=... msg="...")
// to a log level and a clean message for the log panel.
func parseCoreLine(line string) (int, string) {
	lv := 0
	switch extractLogfmt(line, "level") {
	case "warning", "warn":
		lv = 1
	case "error", "fatal":
		lv = 2
	}
	if msg := extractLogfmt(line, "msg"); msg != "" {
		return lv, msg
	}
	return lv, line
}

// extractLogfmt pulls the value of key from a logfmt line. Values are quoted
// (msg="...") or bare words (level=info).
func extractLogfmt(line, key string) string {
	i := strings.Index(line, key+"=")
	if i < 0 {
		return ""
	}
	rest := line[i+len(key)+1:]
	if !strings.HasPrefix(rest, `"`) {
		if j := strings.IndexByte(rest, ' '); j >= 0 {
			rest = rest[:j]
		}
		return rest
	}
	rest = rest[1:]
	if j := strings.IndexByte(rest, '"'); j >= 0 {
		return rest[:j]
	}
	return rest
}

// coloCountry maps a Cloudflare colo code (metro IATA) to its ISO country,
// so the endpoint list and status tiles can show a flag next to it.
var coloCountry = map[string]string{
	// United States
	"LAX": "US", "SEA": "US", "SJC": "US", "SFO": "US", "DFW": "US",
	"IAD": "US", "EWR": "US", "JFK": "US", "ORD": "US", "MIA": "US",
	"ATL": "US", "BOS": "US", "PHX": "US", "DEN": "US", "LAS": "US",
	"PDX": "US", "MCI": "US", "SLC": "US", "DTW": "US", "MSP": "US",
	"CLT": "US", "BNA": "US", "PIT": "US", "CLE": "US", "IND": "US",
	"CMH": "US", "RDU": "US", "TPA": "US", "AUS": "US", "SAT": "US",
	// Canada
	"YYZ": "CA", "YVR": "CA", "YOW": "CA", "YUL": "CA", "YYC": "CA",
	// Latin America
	"GRU": "BR", "GIG": "BR", "POA": "BR", "CWB": "BR", "BOG": "CO",
	"LIM": "PE", "SCL": "CL", "EZE": "AR", "MEX": "MX", "QRO": "MX",
	"CCS": "VE", "SJO": "CR", "PTY": "PA",
	// Europe
	"LHR": "GB", "MAN": "GB", "EDI": "GB", "AMS": "NL", "FRA": "DE",
	"MUC": "DE", "DUS": "DE", "HAM": "DE", "BER": "DE", "CDG": "FR",
	"MRS": "FR", "LYS": "FR", "MXP": "IT", "FCO": "IT", "MAD": "ES",
	"BCN": "ES", "ARN": "SE", "CPH": "DK", "OSL": "NO", "HEL": "FI",
	"WAW": "PL", "VIE": "AT", "ZRH": "CH", "GVA": "CH", "BRU": "BE",
	"LIS": "PT", "PRG": "CZ", "BUD": "HU", "OTP": "RO", "SOF": "BG",
	"ATH": "GR", "DUB": "IE", "LUX": "LU", "KEF": "IS",
	// Middle East / Africa
	"DXB": "AE", "FJR": "AE", "DOH": "QA", "KWI": "KW", "RUH": "SA",
	"TLV": "IL", "IST": "TR", "JNB": "ZA", "CPT": "ZA", "NBO": "KE",
	"LOS": "NG", "CAI": "EG", "CMN": "MA",
	// Asia-Pacific
	"SIN": "SG", "HKG": "HK", "NRT": "JP", "KIX": "JP", "ICN": "KR",
	"TPE": "TW", "BOM": "IN", "DEL": "IN", "MAA": "IN", "BLR": "IN",
	"BKK": "TH", "SGN": "VN", "HAN": "VN", "MNL": "PH", "CGK": "ID",
	"DPS": "ID", "KUL": "MY", "PEN": "MY", "SYD": "AU", "MEL": "AU",
	"PER": "AU", "BNE": "AU", "AKL": "NZ", "WLG": "NZ",
	// CIS
	"SVO": "RU", "LED": "RU", "ALA": "KZ", "TAS": "UZ", "KBP": "UA",
	"MSQ": "BY",
}

func orDash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

func latencyText(ms int64) string {
	if ms <= 0 {
		return "—"
	}
	return strconv.FormatInt(ms, 10) + "ms"
}

func sizeText(b int64) string {
	if b >= 1<<20 {
		return strconv.FormatFloat(float64(b)/(1<<20), 'f', 1, 64) + " MB"
	}
	return strconv.FormatInt(b/1024, 10) + " KB"
}

// surfacePxH is the height, in device pixels, of the surface the current frame
// is being painted on. Painters that must reach the window edge (the rail and
// its version line) use it instead of the form's client rectangle, which can be
// one caption shorter during the first frames.
func (u *natUI) surfacePxH() int { return u.surfaceH }

// defaultFontSpecs is the one type ramp: sizes are the mock's CSS pixels times
// 0.5625 (0.75 to the 1080 grid, 0.75 more from pixels to points), floored at
// 7pt so Chinese glyphs stay legible. It lives in its own function so the
// offscreen renderer builds exactly the faces the window does.
// fontScaleName is the active type scale. It reads the live settings, falling
// back to medium so the font ramp is always buildable.
func (u *natUI) fontScaleName() string {
	if u.m == nil || u.m.set.FontScale == "" {
		return fontMedium
	}
	return u.m.set.FontScale
}

func defaultFontSpecs(u *natUI) []fontSpec {
	// One design unit is one mock pixel; one Windows point is 4/3 of those. So a
	// face the mock draws at Npx is NewFont(N*3/4). The ladder used to multiply
	// by 0.75 TWICE (mock px -> 1080 grid, then grid px -> points), which is why
	// every label came out at 56% of the approved size even at 100% scaling.
	// The user's own scale multiplies the mock's sizes; medium is 1.0, so an
	// untouched install is exactly the approved art. The base factor is 0.72
	// rather than 0.75: the art's 15px body text renders larger on Windows than
	// it does in a browser (no subpixel hinting at these sizes), and every
	// report of "文字有点大，尤其菜单栏" landed on the same 4% — the medium rung
	// now sits where the approved screenshots look.
	scale := fontScaleFactor(u.fontScaleName())
	pt := func(mockPx float64) int {
		v := int(math.Round(mockPx * 0.72 * scale))
		if v < 7 {
			v = 7
		}
		return v
	}
	return []fontSpec{
		{&u.f.f8, uiFont, pt(11), 0},                  // caption / hint
		{&u.f.f9, uiFont, pt(12.5), 0},                // label, list text
		{&u.f.f10, uiFont, pt(13.5), 0},               // body
		{&u.f.f10b, uiFont, pt(13.5), walk.FontBold},  // body, emphasised
		{&u.f.f11b, uiFont, pt(14.5), walk.FontBold},  // card title
		{&u.f.f12b, uiFont, pt(15), walk.FontBold},    // stat value, tab
		{&u.f.f12, uiFont, pt(12.5), 0},               // small
		{&u.f.f13, uiFont, pt(13), 0},                 // sidebar status
		{&u.f.f13b, uiFont, pt(15), walk.FontBold},    // brand, button word
		{&u.f.f14, uiFont, pt(15), 0},                 // list row name
		{&u.f.f15, uiFont, pt(17), 0},                 // nav labels
		{&u.f.f15b, uiFont, pt(20), walk.FontBold},    // page title
		{&u.f.f16b, uiFont, pt(17), walk.FontBold},    // sidebar item
		{&u.f.f17, uiFont, pt(17), 0},                 // node table rows
		{&u.f.f17b, uiFont, pt(19), walk.FontBold},    // big value (IP, rate, ms)
		{&u.f.f18b, uiFont, pt(20), walk.FontBold},    // display
		{&u.f.f22b, uiFont, pt(22), walk.FontBold},    // display, large
		{&u.f.f25b, uiFont, pt(26), walk.FontBold},    // hero
		{&u.f.f30b, uiFont, pt(30), walk.FontBold},    // hero, large
		{&u.f.fmono, "Consolas", pt(12), 0},           // small mono
		{&u.f.fmonoM, "Consolas", pt(12.5), 0},        // log rows, latency
		{&u.f.fmonoL, "Consolas", pt(16), 0},          // session clock
		{&u.f.fmonoV, "Consolas", pt(19), 0},          // IP / ms / rates
}
}
