package shell

import (
	"log"
	"runtime"
	"sync"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/i18n"

	"github.com/signalridge/armari/internal/app/actions"
	"github.com/signalridge/armari/locales"
)

type globalShortcutBinder interface {
	Register(acc, description string, fn func()) error
	Unregister(acc string)
}

type mygoGlobalShortcutBinder struct{}

func (mygoGlobalShortcutBinder) Register(acc, description string, fn func()) error {
	return mygo.GlobalShortcut.RegisterWith(acc, mygo.GlobalShortcutOptions{
		Description: description,
	}, fn)
}

func (mygoGlobalShortcutBinder) Unregister(acc string) {
	mygo.GlobalShortcut.Unregister(acc)
}

type quickPastePanel interface {
	Show()
	Hide()
	Focus()
	IsVisible() bool
	Size() (int, int)
	SetPosition(x, y int)
	SetTitle(title string)
	Close()
}

type mygoQuickPastePanel struct {
	w *mygo.Window
}

func (p mygoQuickPastePanel) Show()                 { p.w.Show() }
func (p mygoQuickPastePanel) Hide()                 { p.w.Hide() }
func (p mygoQuickPastePanel) Focus()                { p.w.Focus() }
func (p mygoQuickPastePanel) IsVisible() bool       { return p.w.IsVisible() }
func (p mygoQuickPastePanel) Size() (int, int)      { return p.w.Size() }
func (p mygoQuickPastePanel) SetPosition(x, y int)  { p.w.SetPosition(x, y) }
func (p mygoQuickPastePanel) SetTitle(title string) { p.w.SetTitle(title) }
func (p mygoQuickPastePanel) Close()                { p.w.Close() }

type quickPasteManager struct {
	mu       sync.Mutex
	panel    quickPastePanel
	binder   globalShortcutBinder
	boundAcc string
	quitting bool
	onShown  func()
}

func newQuickPasteManager(binder globalShortcutBinder, onShown func()) *quickPasteManager {
	if binder == nil {
		binder = mygoGlobalShortcutBinder{}
	}
	return &quickPasteManager{
		binder:  binder,
		onShown: onShown,
	}
}

func (m *quickPasteManager) InitWindow() {
	panel := mygo.NewWindow(mygo.WindowOptions{
		Title:           locales.In(i18n.Locale()).QuickPasteTitle(),
		Panel:           true,
		Hidden:          true,
		Frameless:       true,
		Width:           640,
		Height:          420,
		MinWidth:        480,
		MinHeight:       300,
		BackgroundColor: "light-dark(#f6f5f1, #201f1c)",
		CornerRadius:    12,
		URL:             "/#/quick-paste",
	})
	installMainWindowNavigationPolicy(panel.Page())
	panel.OnClose(func(e *mygo.CloseEvent) {
		m.mu.Lock()
		quitting := m.quitting
		m.mu.Unlock()
		if !quitting {
			e.PreventDefault()
			panel.Hide()
		}
	})
	panel.OnBlur(func() {
		panel.Hide()
	})
	mygo.App.OnBeforeQuit(func(*mygo.QuitEvent) {
		m.mu.Lock()
		m.quitting = true
		m.mu.Unlock()
	})

	m.mu.Lock()
	m.panel = mygoQuickPastePanel{w: panel}
	m.mu.Unlock()
}

func (m *quickPasteManager) Show() {
	m.mu.Lock()
	panel := m.panel
	onShown := m.onShown
	m.mu.Unlock()
	if panel == nil {
		return
	}

	if mygo.App.IsReady() {
		pt := mygo.Screen.CursorScreenPoint()
		d := mygo.Screen.DisplayNearestPoint(pt)
		if d.WorkArea.Width > 0 && d.WorkArea.Height > 0 {
			w, h := panel.Size()
			if w <= 0 {
				w = 640
			}
			if h <= 0 {
				h = 420
			}
			x := d.WorkArea.X + (d.WorkArea.Width-w)/2
			y := d.WorkArea.Y + (d.WorkArea.Height-h)/3
			panel.SetPosition(x, y)
		}
	}

	panel.Show()
	panel.Focus()
	if onShown != nil {
		onShown()
	}
}

func (m *quickPasteManager) Hide() {
	m.mu.Lock()
	panel := m.panel
	m.mu.Unlock()
	if panel != nil {
		panel.Hide()
	}
}

func (m *quickPasteManager) Toggle() {
	m.mu.Lock()
	panel := m.panel
	m.mu.Unlock()
	if panel == nil {
		return
	}
	if panel.IsVisible() {
		m.Hide()
		return
	}
	m.Show()
}

func (m *quickPasteManager) UpdateTitle(title string) {
	m.mu.Lock()
	panel := m.panel
	m.mu.Unlock()
	if panel != nil {
		panel.SetTitle(title)
	}
}

// SyncShortcut reconciles the system-wide global shortcut for cite.quickPaste
// against keymap overrides from config.toml.
func (m *quickPasteManager) SyncShortcut(keymap map[string]string, goos string) error {
	if goos == "" {
		goos = runtime.GOOS
	}
	res := actions.Resolve(keymap, goos)
	want := res.AcceleratorFor("cite.quickPaste")

	m.mu.Lock()
	cur := m.boundAcc
	if cur == want {
		m.mu.Unlock()
		return nil
	}
	if cur != "" {
		m.binder.Unregister(cur)
		m.boundAcc = ""
	}
	m.mu.Unlock()

	if want == "" {
		return nil
	}
	desc := locales.In(i18n.Locale()).QuickPasteTitle()
	if err := m.binder.Register(want, desc, m.Toggle); err != nil {
		return err
	}
	m.mu.Lock()
	m.boundAcc = want
	m.mu.Unlock()
	return nil
}

func (m *quickPasteManager) Stop() {
	m.mu.Lock()
	cur := m.boundAcc
	m.boundAcc = ""
	m.quitting = true
	panel := m.panel
	m.panel = nil
	m.mu.Unlock()

	if cur != "" {
		m.binder.Unregister(cur)
	}
	if panel != nil {
		panel.Close()
	}
}

func syncQuickPasteShortcutForManager(m *quickPasteManager, keymap map[string]string) {
	if m == nil {
		return
	}
	if err := m.SyncShortcut(keymap, runtime.GOOS); err != nil {
		log.Printf("armari: register quick-paste global shortcut: %v", err)
	}
}
