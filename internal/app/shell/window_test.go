package shell

import (
	"slices"
	"testing"

	"github.com/egoist/mygo"
)

type fakeMainWindowPage struct {
	willNavigate []func(e *mygo.NavigateEvent)
	openHandler  func(req mygo.WindowOpenRequest) *mygo.WindowOptions
}

func (f *fakeMainWindowPage) OnWillNavigate(fn func(e *mygo.NavigateEvent)) func() {
	f.willNavigate = append(f.willNavigate, fn)
	return func() {}
}

func (f *fakeMainWindowPage) SetWindowOpenHandler(fn func(req mygo.WindowOpenRequest) *mygo.WindowOptions) {
	f.openHandler = fn
}

func (f *fakeMainWindowPage) fireNavigate(rawURL string, userInitiated bool) bool {
	e := &mygo.NavigateEvent{URL: rawURL, UserInitiated: userInitiated}
	for _, fn := range f.willNavigate {
		fn(e)
	}
	return !e.DefaultPrevented()
}

func TestMainWindowNavigationPolicy(t *testing.T) {
	fakePage := &fakeMainWindowPage{}
	var openedExternal []string

	origOpen := openMainWindowPage
	origExternal := openExternalURL
	t.Cleanup(func() {
		openMainWindowPage = origOpen
		openExternalURL = origExternal
	})

	var gotOpts mygo.WindowOptions
	openMainWindowPage = func(opts mygo.WindowOptions) mainWindowPage {
		gotOpts = opts
		return fakePage
	}
	openExternalURL = func(rawURL string) {
		openedExternal = append(openedExternal, rawURL)
	}

	openMainWindow()

	if gotOpts.URL != "/" {
		t.Fatalf("main window URL = %q, want /", gotOpts.URL)
	}
	if len(fakePage.willNavigate) == 0 {
		t.Fatal("openMainWindow did not install OnWillNavigate policy")
	}
	if fakePage.openHandler == nil {
		t.Fatal("openMainWindow did not install SetWindowOpenHandler policy")
	}

	// Production mode (MYGO_ENV=production): only mygo://localhost is allowed.
	t.Setenv("MYGO_ENV", "production")
	t.Setenv("MYGO_DEV_URL", "http://localhost:5173")

	allowedProd := []string{
		"mygo://localhost/",
		"mygo://localhost/papers/123?tab=notes#top",
		"MYGO://LOCALHOST/settings",
	}
	for _, u := range allowedProd {
		if !fakePage.fireNavigate(u, true) {
			t.Errorf("production frontend URL %q was blocked", u)
		}
	}
	if len(openedExternal) != 0 {
		t.Errorf("allowed frontend URLs triggered external open: %v", openedExternal)
	}

	// External HTTP(S) links with user gesture are canceled in-window and opened externally.
	externalUser := []string{
		"https://doi.org/10.1145/3442188.3445922",
		"http://example.com/paper",
		"http://localhost:5173/", // dev server is NOT allowed in production
	}
	for _, u := range externalUser {
		if fakePage.fireNavigate(u, true) {
			t.Errorf("external URL %q was allowed to navigate main window", u)
		}
	}
	if !slices.Equal(openedExternal, externalUser) {
		t.Errorf("openedExternal = %v, want %v", openedExternal, externalUser)
	}

	// Script-initiated external navigation is canceled and must not spawn external browser.
	openedExternal = nil
	if fakePage.fireNavigate("https://evil.example/redirect", false) {
		t.Error("script-initiated external navigation was allowed")
	}
	if len(openedExternal) != 0 {
		t.Errorf("script-initiated navigation opened external browser: %v", openedExternal)
	}

	// Non-HTTP(S) and non-frontend URLs are blocked without external launch.
	blockedInternalOrUnsafe := []string{
		"armari-pdf://localhost/v1",
		"file:///etc/passwd",
		"javascript:alert(1)",
		"data:text/html,<script>alert(1)</script>",
		"mygo://evil.example/",
		"mygo://user@localhost/",
		"about:blank",
	}
	for _, u := range blockedInternalOrUnsafe {
		if fakePage.fireNavigate(u, true) {
			t.Errorf("disallowed URL %q was allowed to navigate main window", u)
		}
	}
	if len(openedExternal) != 0 {
		t.Errorf("non-HTTP URLs opened external browser: %v", openedExternal)
	}

	// Dev mode: MYGO_DEV_URL is allowed in-window, other localhost ports are blocked.
	t.Setenv("MYGO_ENV", "development")
	t.Setenv("MYGO_DEV_URL", "http://localhost:5173")
	if !fakePage.fireNavigate("http://localhost:5173/reader", true) {
		t.Error("dev server URL was blocked in dev mode")
	}
	if fakePage.fireNavigate("http://localhost:8080/", true) {
		t.Error("unrelated localhost port was allowed in dev mode")
	}
	if len(openedExternal) != 1 || openedExternal[0] != "http://localhost:8080/" {
		t.Errorf("unexpected external opens in dev mode: %v", openedExternal)
	}

	// WindowOpenHandler (target="_blank" / window.open): never opens app window;
	// user-initiated external http(s) opens in browser, others are silently denied.
	openedExternal = nil
	if w := fakePage.openHandler(mygo.WindowOpenRequest{URL: "https://arxiv.org/abs/2401.12345", UserInitiated: true}); w != nil {
		t.Errorf("WindowOpenHandler returned non-nil window: %+v", w)
	}
	if w := fakePage.openHandler(mygo.WindowOpenRequest{URL: "https://popup.example/", UserInitiated: false}); w != nil {
		t.Errorf("WindowOpenHandler returned non-nil window for popup: %+v", w)
	}
	if w := fakePage.openHandler(mygo.WindowOpenRequest{URL: "armari-pdf://localhost/v1", UserInitiated: true}); w != nil {
		t.Errorf("WindowOpenHandler returned non-nil window for armari-pdf: %+v", w)
	}
	if !slices.Equal(openedExternal, []string{"https://arxiv.org/abs/2401.12345"}) {
		t.Errorf("WindowOpenHandler openedExternal = %v, want [https://arxiv.org/abs/2401.12345]", openedExternal)
	}
}

func TestMainWindowOptionsByPlatform(t *testing.T) {
	mac := mainWindowOptions("darwin")
	if mac.TitleBarStyle != mygo.TitleBarHidden {
		t.Errorf("darwin TitleBarStyle = %q, want %q", mac.TitleBarStyle, mygo.TitleBarHidden)
	}
	if mac.TrafficLightPosition == nil || mac.TrafficLightPosition.X != 16 || mac.TrafficLightPosition.Y != 17 {
		t.Errorf("darwin TrafficLightPosition = %+v, want {16 17}", mac.TrafficLightPosition)
	}
	if !mac.Transparent || mac.Vibrancy != mygo.VibrancySidebar {
		t.Errorf("darwin vibrancy = (%v, %q), want (true, %q)", mac.Transparent, mac.Vibrancy, mygo.VibrancySidebar)
	}

	win := mainWindowOptions("windows")
	if win.TitleBarStyle != mygo.TitleBarHidden || win.TitleBarHeight != 48 {
		t.Errorf("windows titlebar = (%q, %d), want (%q, 48)", win.TitleBarStyle, win.TitleBarHeight, mygo.TitleBarHidden)
	}
	if win.Width != 1240 || win.Height != 740 {
		t.Errorf("windows size = %dx%d, want 1240x740", win.Width, win.Height)
	}
	if !win.Transparent || win.Vibrancy != mygo.VibrancySidebar {
		t.Errorf("windows vibrancy = (%v, %q), want (true, %q)", win.Transparent, win.Vibrancy, mygo.VibrancySidebar)
	}

	lin := mainWindowOptions("linux")
	if lin.TitleBarStyle != mygo.TitleBarHidden || lin.TitleBarHeight != 48 {
		t.Errorf("linux titlebar = (%q, %d), want (%q, 48)", lin.TitleBarStyle, lin.TitleBarHeight, mygo.TitleBarHidden)
	}
	if lin.Transparent {
		t.Errorf("linux Transparent = true, want false so GTK CSD shadows remain enabled")
	}
}
