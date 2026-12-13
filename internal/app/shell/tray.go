package shell

import (
	_ "embed"
	"log"
	"sync"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/i18n"

	"github.com/signalridge/armari/locales"
)

// trayIcon is the monochrome template glyph (black on transparent, 32x32);
// see resources/icon/src/armari-tray-template.svg.
//
//go:embed tray_icon.png
var trayIcon []byte

// residency tracks whether the app stays resident after its window is closed
// (spec.md §3.1, M-A-15). The main window is only hidden while a tray icon
// exists to bring it back; a real quit (tray Quit, Cmd+Q, OS logout) lets it close.
type residency struct {
	mu         sync.Mutex
	trayActive bool
	quitting   bool
}

var bgResidency residency

func (r *residency) setTrayActive(v bool) {
	r.mu.Lock()
	r.trayActive = v
	r.mu.Unlock()
}

func (r *residency) markQuitting() {
	r.mu.Lock()
	r.quitting = true
	r.mu.Unlock()
}

func (r *residency) clearQuitting() {
	r.mu.Lock()
	r.quitting = false
	r.mu.Unlock()
}

// hideOnClose reports whether closing the main window should hide it instead.
func (r *residency) hideOnClose() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.trayActive && !r.quitting
}

// quitOnLastClose reports whether closing the main window must end the app
// because nothing could reopen it: no tray icon on a platform where the Dock
// is not there to bring it back.
func (r *residency) quitOnLastClose(goos string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return !r.trayActive && !r.quitting && goos != "darwin"
}

// trayActions are the effects of the tray menu entries.
type trayActions struct {
	Open       func()
	QuickPaste func()
	Quit       func()
}

// buildTrayMenu builds the tray / menu bar menu in the given language.
func buildTrayMenu(msgs locales.Messages, act trayActions) *mygo.Menu {
	call := func(fn func()) func(*mygo.MenuItem, *mygo.Window) {
		return func(*mygo.MenuItem, *mygo.Window) {
			if fn != nil {
				fn()
			}
		}
	}
	return mygo.NewMenu([]*mygo.MenuItem{
		{ID: "tray.open", Label: msgs.TrayOpenWindow(), Click: call(act.Open)},
		{ID: "tray.quickPaste", Label: msgs.TrayQuickPaste(), Click: call(act.QuickPaste)},
		mygo.Separator(),
		{ID: "tray.quit", Label: msgs.TrayQuit(), Click: call(act.Quit)},
	})
}

// handleActivate shows the main window when the app is re-activated (Dock
// icon click on macOS) while no window is visible.
func handleActivate(hasVisibleWindows bool, open func()) {
	if !hasVisibleWindows && open != nil {
		open()
	}
}

// trayController owns the tray icon.
type trayController struct {
	tray *mygo.Tray
	act  trayActions
}

// installTray adds the menu bar / tray icon. It returns nil (and the main
// window then closes normally) when the platform has no tray.
func installTray(act trayActions) *trayController {
	tray, err := mygo.NewTray(mygo.TrayOptions{
		ID:             "armari",
		Icon:           trayIcon,
		IconIsTemplate: true,
		ToolTip:        locales.AppTitle(),
		Menu:           buildTrayMenu(locales.In(i18n.Locale()), act),
	})
	if err != nil {
		log.Printf("armari: tray unavailable, closing the window will quit: %v", err)
		return nil
	}
	bgResidency.setTrayActive(true)
	log.Printf("armari: tray icon installed")
	return &trayController{tray: tray, act: act}
}

// refresh rebuilds the menu for locale after a language change.
func (c *trayController) refresh(locale string) {
	if c == nil || c.tray == nil {
		return
	}
	if locale == "" {
		locale = i18n.Locale()
	}
	c.tray.SetMenu(buildTrayMenu(locales.In(locale), c.act))
	c.tray.SetToolTip(locales.In(locale).AppTitle())
}

func (c *trayController) destroy() {
	if c == nil || c.tray == nil {
		return
	}
	bgResidency.setTrayActive(false)
	c.tray.Destroy()
	c.tray = nil
}

// trayActionsFor wires the tray entries to the runtime.
func trayActionsFor(rt *DesktopRuntime) trayActions {
	return trayActions{
		Open: focusOrOpenMainWindow,
		QuickPaste: func() {
			if rt.SetupPending() {
				return
			}
			if qp := rt.QuickPaste(); qp != nil {
				qp.Show()
			}
		},
		Quit: func() { mygo.App.Quit() },
	}
}
