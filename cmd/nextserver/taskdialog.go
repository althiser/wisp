//go:build windows

package main

import (
	"encoding/binary"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The NextServer window is a Windows Task Dialog (TaskDialogIndirect, Common
// Controls 6, which the manifest in winres\winres.json asks for). It runs on
// its own locked OS thread; pages change with TDM_NAVIGATE_PAGE, so it stays
// one window from the first page to the result. This file only draws the
// pages that launchui.go decides on.

var (
	modComctl32            = windows.NewLazySystemDLL("comctl32.dll")
	procTaskDialogIndirect = modComctl32.NewProc("TaskDialogIndirect")
	modUser32              = windows.NewLazySystemDLL("user32.dll")
	procSendMessage        = modUser32.NewProc("SendMessageW")
)

const (
	tdfEnableHyperlinks        = 0x0001
	tdfAllowDialogCancellation = 0x0008
	tdfUseCommandLinks         = 0x0010
	tdfShowMarqueeProgressBar  = 0x0400

	tdcbfCloseButton = 0x0020

	idCancel = 2
	idClose  = 8

	wmUser                             = 0x0400
	tdmNavigatePage                    = wmUser + 101
	tdmClickButton                     = wmUser + 102
	tdmEnableButton                    = wmUser + 111
	tdmSetProgressBarMarquee           = wmUser + 107
	tdmSetElementText                  = wmUser + 108
	tdeContent                         = 0
	tdmSetButtonElevationRequiredState = wmUser + 115

	tdnCreated          = 0
	tdnNavigated        = 1
	tdnButtonClicked    = 2
	tdnHyperlinkClicked = 3
	tdnDestroyed        = 5

	sOK    = 0
	sFalse = 1

	// TASKDIALOGCONFIG is byte-packed (commctrl.h wraps it in pshpack1);
	// these are its x64 offsets.
	tdcSize        = 160
	offFlags       = 20
	offCommon      = 24
	offTitle       = 28
	offMainIcon    = 36
	offInstruction = 44
	offContent     = 52
	offCButtons    = 60
	offPButtons    = 64
	offDefault     = 72
	offExpanded    = 100
	offExpandedCtl = 108
	offCollapsed   = 116
	offFooter      = 132
	offCallback    = 140
	tdButtonSize   = 12 // TASKDIALOG_BUTTON, packed: int + pointer
)

// Stock icons: MAKEINTRESOURCEW(-1 ... -3).
var tdIcons = map[pageIcon]uintptr{iconWarning: 0xFFFF, iconError: 0xFFFE, iconInfo: 0xFFFD}

// tdPage is a page laid out for TaskDialogIndirect. Its config holds raw
// pointers to the strings in keep, which this struct keeps alive.
type tdPage struct {
	cfg     [tdcSize]byte
	buttons []byte
	keep    [][]uint16
	ids     map[int32]action
	hrefs   map[string]action
	shields []int32
	busy    bool
	gen     uint64
}

type tdEvent struct {
	gen uint64
	act action
}

// taskDialogUI implements launchUI.
type taskDialogUI struct {
	onShown func()

	mu      sync.Mutex
	hwnd    uintptr
	cur     *tdPage
	pages   []*tdPage // every page shown, kept alive until the window closes
	gen     uint64
	started bool
	err     error

	events  chan tdEvent
	created chan struct{}
	done    chan struct{}
	force   atomic.Bool // the next button click closes the window
}

var (
	activeDialog   *taskDialogUI
	tdCallbackOnce sync.Once
	tdCallbackPtr  uintptr
)

func newTaskDialogUI(onShown func()) (*taskDialogUI, error) {
	if err := procTaskDialogIndirect.Find(); err != nil {
		return nil, fmt.Errorf("Task Dialog unavailable (Common Controls 6 not loaded): %w", err)
	}
	tdCallbackOnce.Do(func() { tdCallbackPtr = syscall.NewCallback(tdCallback) })
	return &taskDialogUI{onShown: onShown, events: make(chan tdEvent, 16), created: make(chan struct{}), done: make(chan struct{})}, nil
}

func (d *taskDialogUI) Err() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.err
}

func (d *taskDialogUI) Show(p page) action {
	pg := renderPage(p)
	if !d.display(pg) {
		return actClose
	}
	for {
		select {
		case ev := <-d.events:
			if ev.act == actClose || ev.gen == pg.gen {
				return ev.act
			}
		case <-d.done:
			return actClose
		}
	}
}

func (d *taskDialogUI) Busy(p page, work func(stage func(string))) {
	pg := renderPage(p)
	pg.busy = true
	d.display(pg)
	work(func(s string) { d.setContent(pg, p.Content+"\n\n"+s) })
}

// setContent replaces the text of pg while it is the page shown.
func (d *taskDialogUI) setContent(pg *tdPage, text string) {
	u, err := windows.UTF16FromString(strings.ReplaceAll(text, "\x00", ""))
	if err != nil {
		return
	}
	d.mu.Lock()
	hwnd, cur := d.hwnd, d.cur
	if cur == pg {
		pg.keep = append(pg.keep, u) // the window reads it; keep it alive
	}
	d.mu.Unlock()
	if cur != pg || hwnd == 0 {
		return
	}
	select {
	case <-d.done:
		return
	default:
	}
	procSendMessage.Call(hwnd, tdmSetElementText, tdeContent, uintptr(unsafe.Pointer(&u[0])))
}

func (d *taskDialogUI) Close() {
	d.mu.Lock()
	hwnd, started := d.hwnd, d.started
	d.mu.Unlock()
	if !started || hwnd == 0 {
		return
	}
	select {
	case <-d.done:
		return
	default:
	}
	d.force.Store(true)
	procSendMessage.Call(hwnd, tdmClickButton, idCancel, 0)
	<-d.done
}

// display shows pg: it opens the window with it, or navigates the open
// window to it. It reports false when the window is not (or no longer) up.
func (d *taskDialogUI) display(pg *tdPage) bool {
	d.mu.Lock()
	d.gen++
	pg.gen = d.gen
	d.cur = pg
	d.pages = append(d.pages, pg)
	started, hwnd := d.started, d.hwnd
	d.started = true
	d.mu.Unlock()
	if started {
		select {
		case <-d.done:
			return false
		default:
		}
		procSendMessage.Call(hwnd, tdmNavigatePage, 0, uintptr(unsafe.Pointer(&pg.cfg[0])))
		return true
	}
	activeDialog = d
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		hr, _, _ := procTaskDialogIndirect.Call(uintptr(unsafe.Pointer(&pg.cfg[0])), 0, 0, 0)
		if int32(hr) < 0 {
			d.mu.Lock()
			if d.hwnd == 0 {
				d.err = fmt.Errorf("TaskDialogIndirect failed: 0x%08X", uint32(hr))
			}
			d.mu.Unlock()
		}
		elevationOwner.Store(0)
		close(d.done)
	}()
	select {
	case <-d.created:
		if d.onShown != nil {
			d.onShown()
		}
		return true
	case <-d.done:
		return false
	}
}

func (d *taskDialogUI) current() *tdPage {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.cur
}

func (d *taskDialogUI) send(gen uint64, a action) {
	select {
	case d.events <- tdEvent{gen, a}:
	default: // a burst of clicks; the rest are dropped
	}
}

// setup applies what the config cannot say: shields, the moving bar, and
// a disabled Close while busy.
func (d *taskDialogUI) setup(hwnd uintptr) {
	pg := d.current()
	if pg == nil {
		return
	}
	for _, id := range pg.shields {
		procSendMessage.Call(hwnd, tdmSetButtonElevationRequiredState, uintptr(id), 1)
	}
	if pg.busy {
		procSendMessage.Call(hwnd, tdmSetProgressBarMarquee, 1, 0)
		procSendMessage.Call(hwnd, tdmEnableButton, idClose, 0)
	}
}

// tdCallback runs on the window's thread. It never blocks: choices go to
// the events channel, and the window stays open (S_FALSE) until Close.
func tdCallback(hwnd, msg, wparam, lparam, _ uintptr) uintptr {
	d := activeDialog
	if d == nil {
		return sOK
	}
	switch msg {
	case tdnCreated:
		d.mu.Lock()
		d.hwnd = hwnd
		d.mu.Unlock()
		elevationOwner.Store(hwnd)
		d.setup(hwnd)
		close(d.created)
	case tdnNavigated:
		d.setup(hwnd)
	case tdnButtonClicked:
		if d.force.Load() {
			return sOK
		}
		pg := d.current()
		if pg == nil || pg.busy {
			return sFalse
		}
		id := int32(wparam)
		if id == idCancel || id == idClose {
			d.send(pg.gen, actClose)
			return sOK
		}
		if a, ok := pg.ids[id]; ok {
			d.send(pg.gen, a)
		}
		return sFalse
	case tdnHyperlinkClicked:
		pg := d.current()
		if pg == nil || pg.busy {
			return sOK
		}
		href := windows.UTF16PtrToString(*(**uint16)(unsafe.Pointer(&lparam)))
		if a, ok := pg.hrefs[href]; ok {
			d.send(pg.gen, a)
		}
	case tdnDestroyed:
		d.mu.Lock()
		gen := d.gen
		d.mu.Unlock()
		d.send(gen, actClose)
	}
	return sOK
}

// renderPage lays p out as a TASKDIALOGCONFIG.
func renderPage(p page) *tdPage {
	pg := &tdPage{ids: map[int32]action{}, hrefs: map[string]action{}}
	str := func(s string) uintptr {
		if s == "" {
			return 0
		}
		u, err := windows.UTF16FromString(strings.ReplaceAll(s, "\x00", ""))
		if err != nil {
			return 0
		}
		pg.keep = append(pg.keep, u)
		return uintptr(unsafe.Pointer(&u[0]))
	}
	put32 := func(off int, v uint32) { binary.LittleEndian.PutUint32(pg.cfg[off:], v) }
	put64 := func(off int, v uintptr) { binary.LittleEndian.PutUint64(pg.cfg[off:], uint64(v)) }

	var flags, common uint32
	if !p.Progress {
		flags |= tdfAllowDialogCancellation
	} else {
		flags |= tdfShowMarqueeProgressBar
	}
	if p.Close || p.Progress {
		common |= tdcbfCloseButton
	}
	choices := p.Buttons
	if len(p.Links) > 0 {
		flags |= tdfUseCommandLinks
		choices = p.Links
	}
	defaultID := int32(0)
	if p.Default == actClose && p.Close {
		defaultID = idClose
	}
	if len(choices) > 0 {
		pg.buttons = make([]byte, tdButtonSize*len(choices))
		for i, c := range choices {
			id := int32(100 + i)
			text := c.Text
			if c.Note != "" && len(p.Links) > 0 {
				text += "\n" + c.Note
			}
			binary.LittleEndian.PutUint32(pg.buttons[i*tdButtonSize:], uint32(id))
			binary.LittleEndian.PutUint64(pg.buttons[i*tdButtonSize+4:], uint64(str(text)))
			pg.ids[id] = c.Act
			if c.Shield {
				pg.shields = append(pg.shields, id)
			}
			if c.Act == p.Default {
				defaultID = id
			}
		}
		put32(offCButtons, uint32(len(choices)))
		put64(offPButtons, uintptr(unsafe.Pointer(&pg.buttons[0])))
	}
	footer := p.Footer
	for _, c := range p.FooterLinks {
		flags |= tdfEnableHyperlinks
		href := string(c.Act)
		pg.hrefs[href] = c.Act
		if footer != "" {
			footer += " "
		}
		footer += `<a href="` + href + `">` + c.Text + `</a>`
	}

	put32(0, tdcSize)
	put32(offFlags, flags)
	put32(offCommon, common)
	put64(offTitle, str("NextServer"))
	put64(offMainIcon, tdIcons[p.Icon])
	put64(offInstruction, str(p.Heading))
	put64(offContent, str(p.Content))
	put32(offDefault, uint32(defaultID))
	if p.Details != "" {
		put64(offExpanded, str(p.Details))
		put64(offExpandedCtl, str("Hide details"))
		put64(offCollapsed, str("Show details"))
	}
	put64(offFooter, str(footer))
	put64(offCallback, tdCallbackPtr) // no owner window (hwndParent 0): it stands on its own
	return pg
}

var _ launchUI = (*taskDialogUI)(nil)
