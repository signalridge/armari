package shell

import (
	"net/url"
	"os"
	"runtime"
	"strings"
	"sync"

	"github.com/egoist/mygo"

	"github.com/signalridge/armari/locales"
)

type mainWindowPage interface {
	OnWillNavigate(fn func(e *mygo.NavigateEvent)) (off func())
	SetWindowOpenHandler(fn func(req mygo.WindowOpenRequest) *mygo.WindowOptions)
}

var (
	mainWinMu sync.Mutex
	mainWin   *mygo.Window

	openMainWindowPage = func(opts mygo.WindowOptions) mainWindowPage {
		win := mygo.NewWindow(opts)
		setMainWindow(win)
		// Closing the window keeps the app resident behind its tray icon
		// (spec.md §3.1): hide it so a reopen is instant and keeps UI state.
		win.OnClose(func(e *mygo.CloseEvent) {
			if bgResidency.hideOnClose() {
				e.PreventDefault()
				win.Hide()
			}
		})
		win.OnClosed(func() {
			clearMainWindow(win)
			if bgResidency.quitOnLastClose(runtime.GOOS) {
				mygo.App.Quit()
			}
		})
		return win.Page()
	}
	openExternalURL = func(rawURL string) {
		go mygo.Shell.OpenExternal(rawURL)
	}
)

// mainWindowURL is the main window's page URL. With ARMARI_PERF_TRACE set (a
// test-only switch) it carries the probe scenario so the page loads the
// performance probe; otherwise it is plain "/" and the page loads no probe code.
func mainWindowURL() string {
	if os.Getenv("ARMARI_PERF_TRACE") == "" {
		return "/"
	}
	scenario := strings.TrimSpace(os.Getenv("ARMARI_PERF_SCENARIO"))
	if scenario == "" {
		scenario = "start"
	}
	return "/?armari_perf=" + url.QueryEscape(scenario)
}

func setMainWindow(w *mygo.Window) {
	mainWinMu.Lock()
	mainWin = w
	mainWinMu.Unlock()
}

func clearMainWindow(w *mygo.Window) {
	mainWinMu.Lock()
	if mainWin == w {
		mainWin = nil
	}
	mainWinMu.Unlock()
}

func currentMainWindow() *mygo.Window {
	mainWinMu.Lock()
	defer mainWinMu.Unlock()
	return mainWin
}

// openMainWindow opens the library window (spec.md §12.1, §12.4) and installs
// the main-frame navigation restriction required by §7.1.
func openMainWindow() {
	opts := mygo.WindowOptions{
		Title:           locales.AppTitle(),
		Width:           1280,
		Height:          800,
		MinWidth:        960,
		MinHeight:       600,
		BackgroundColor: "light-dark(#f4f4f6, #1a1a1e)",
		StateKey:        "main",
		URL:             mainWindowURL(),
	}
	switch runtime.GOOS {
	case "darwin":
		opts.TitleBarStyle = mygo.TitleBarHidden
		opts.TrafficLightPosition = &mygo.Point{X: 16, Y: 16}
		opts.Transparent = true
		opts.Vibrancy = mygo.VibrancySidebar
	case "windows":
		opts.TitleBarStyle = mygo.TitleBarHidden
		opts.Transparent = true
		opts.Vibrancy = mygo.VibrancySidebar
	}
	page := openMainWindowPage(opts)
	installMainWindowNavigationPolicy(page)
}

func installMainWindowNavigationPolicy(page mainWindowPage) {
	if page == nil {
		return
	}
	page.OnWillNavigate(func(e *mygo.NavigateEvent) {
		if e == nil || isAllowedMainWindowURL(e.URL) {
			return
		}
		e.PreventDefault()
		if e.UserInitiated && isExternalHTTPURL(e.URL) {
			openExternalURL(e.URL)
		}
	})
	page.SetWindowOpenHandler(func(req mygo.WindowOpenRequest) *mygo.WindowOptions {
		if req.UserInitiated && !isAllowedMainWindowURL(req.URL) && isExternalHTTPURL(req.URL) {
			openExternalURL(req.URL)
		}
		return nil
	})
}

func isAllowedMainWindowURL(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil || u.Opaque != "" || u.User != nil {
		return false
	}
	if strings.EqualFold(u.Scheme, "mygo") && strings.EqualFold(u.Host, "localhost") {
		return true
	}
	if mygo.IsDev() {
		if devRaw := strings.TrimSpace(os.Getenv("MYGO_DEV_URL")); devRaw != "" {
			if devU, err := url.Parse(devRaw); err == nil && devU.Scheme != "" && devU.Host != "" {
				if strings.EqualFold(u.Scheme, devU.Scheme) && strings.EqualFold(u.Host, devU.Host) {
					return true
				}
			}
		}
	}
	return false
}

func isExternalHTTPURL(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil || u.Opaque != "" || u.Host == "" {
		return false
	}
	return strings.EqualFold(u.Scheme, "http") || strings.EqualFold(u.Scheme, "https")
}
