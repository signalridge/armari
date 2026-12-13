package shell

import (
	"testing"

	"github.com/egoist/mygo"

	"github.com/signalridge/armari/locales"
)

func TestResidencyHidesWindowOnCloseOnlyWhileResident(t *testing.T) {
	var r residency
	if r.hideOnClose() {
		t.Fatal("no tray icon: closing the window must not hide it")
	}
	r.setTrayActive(true)
	if !r.hideOnClose() {
		t.Fatal("tray icon present: closing the window must hide it")
	}
	r.markQuitting()
	if r.hideOnClose() {
		t.Fatal("quitting: the window must really close")
	}
	r.clearQuitting()
	if !r.hideOnClose() {
		t.Fatal("canceled quit: the window hides again")
	}
}

func TestResidencyQuitsOnLastCloseWithoutTray(t *testing.T) {
	var r residency
	if !r.quitOnLastClose("linux") || !r.quitOnLastClose("windows") {
		t.Fatal("no tray on linux/windows: closing the window must quit")
	}
	if r.quitOnLastClose("darwin") {
		t.Fatal("macOS keeps running behind the Dock icon")
	}
	r.setTrayActive(true)
	if r.quitOnLastClose("linux") {
		t.Fatal("tray present: closing must not quit")
	}
	r.setTrayActive(false)
	r.markQuitting()
	if r.quitOnLastClose("linux") {
		t.Fatal("already quitting: no second quit")
	}
}

func TestTrayMenuEntriesInvokeActions(t *testing.T) {
	var open, paste, quit int
	menu := buildTrayMenu(locales.In("en"), trayActions{
		Open:       func() { open++ },
		QuickPaste: func() { paste++ },
		Quit:       func() { quit++ },
	})
	byID := map[string]*mygo.MenuItem{}
	for _, it := range menu.Items() {
		if it.ID != "" {
			byID[it.ID] = it
		}
	}
	for _, id := range []string{"tray.open", "tray.quickPaste", "tray.quit"} {
		it := byID[id]
		if it == nil {
			t.Fatalf("tray menu missing %s", id)
		}
		it.Click(it, nil)
	}
	if open != 1 || paste != 1 || quit != 1 {
		t.Fatalf("actions open=%d paste=%d quit=%d, want 1 each", open, paste, quit)
	}
}

func TestTrayMenuLocalizedInEveryLocale(t *testing.T) {
	seen := map[string]string{}
	for _, loc := range []string{"en", "zh-Hans", "zh-Hant", "de", "ja"} {
		msgs := locales.In(loc)
		for _, label := range []string{msgs.TrayOpenWindow(), msgs.TrayQuickPaste(), msgs.TrayQuit()} {
			if label == "" {
				t.Fatalf("%s: empty tray label", loc)
			}
		}
		seen[loc] = msgs.TrayQuit()
	}
	if seen["en"] == seen["zh-Hans"] || seen["en"] == seen["de"] || seen["zh-Hans"] == seen["zh-Hant"] {
		t.Fatalf("tray Quit label not localized: %v", seen)
	}
}

func TestHandleActivateOpensWindowOnlyWhenNoneVisible(t *testing.T) {
	opened := 0
	handleActivate(true, func() { opened++ })
	if opened != 0 {
		t.Fatal("visible window: activation must not open another")
	}
	handleActivate(false, func() { opened++ })
	if opened != 1 {
		t.Fatalf("no visible window: opened=%d, want 1", opened)
	}
}

func TestTrayIconEmbedded(t *testing.T) {
	if len(trayIcon) < 8 || string(trayIcon[1:4]) != "PNG" {
		t.Fatal("tray icon is not an embedded PNG")
	}
}
