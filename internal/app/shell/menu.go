package shell

import (
	"context"
	"log"
	"runtime"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/i18n"

	"github.com/signalridge/armari/internal/app/actions"
	"github.com/signalridge/armari/locales"
)

func runtimeKeymap(rt *DesktopRuntime) map[string]string {
	if rt == nil {
		return nil
	}
	c := rt.Container()
	if c == nil || c.Config == nil {
		return nil
	}
	return c.Config.Snapshot().Config.UI.Keymap
}

// buildAppMenu constructs the cross-platform native application menu bar from
// the single action table, reading active ui.keymap overrides directly from rt's config.
func buildAppMenu(ctx context.Context, rt *DesktopRuntime, emitAction func(string)) *mygo.Menu {
	return buildAppMenuForLocale(ctx, i18n.Locale(), rt, emitAction)
}

// buildAppMenuForLocale builds the menu in an explicit locale. The locale
// listener passes the language it was told about, because the language
// mygo reports from inside the callback can still be the previous one.
func buildAppMenuForLocale(ctx context.Context, locale string, rt *DesktopRuntime, emitAction func(string)) *mygo.Menu {
	if locale == "" {
		locale = i18n.Locale()
	}
	return buildAppMenuWithOverrides(ctx, locales.In(locale), rt, emitAction, runtimeKeymap(rt))
}

func buildAppMenuWithOverrides(
	ctx context.Context,
	msgs locales.Messages,
	rt *DesktopRuntime,
	emitAction func(string),
	keymap map[string]string,
) *mygo.Menu {
	resolved := actions.Resolve(keymap, runtime.GOOS)

	// Omit duplicate active accelerators if a conflict is present so two native menu
	// items never bind identically in OS menus.
	claimedCanon := make(map[string]bool, len(resolved.Ordered))

	fileItems := make([]*mygo.MenuItem, 0, 12)
	viewItems := make([]*mygo.MenuItem, 0, 12)

	for _, b := range resolved.Ordered {
		if b.Def.MenuGroup == actions.MenuNone {
			continue
		}
		acc := resolvedMenuAccelerator(b)
		if acc != "" && b.Canonical != "" {
			if claimedCanon[b.Canonical] {
				acc = ""
			} else {
				claimedCanon[b.Canonical] = true
			}
		}
		item := newMenuItemFromAction(ctx, msgs, rt, emitAction, b, acc)
		switch b.Def.MenuGroup {
		case actions.MenuFile:
			if (b.Def.ID == "file.import.files" || b.Def.ID == "settings.open") && len(fileItems) > 0 {
				fileItems = append(fileItems, mygo.Separator())
			}
			fileItems = append(fileItems, item)
		case actions.MenuView:
			viewItems = append(viewItems, item)
		}
	}

	fileItems = append(fileItems,
		mygo.Separator(),
		&mygo.MenuItem{Role: mygo.RoleClose},
	)
	if runtime.GOOS != "darwin" {
		fileItems = append(fileItems, &mygo.MenuItem{Role: mygo.RoleQuit})
	}

	viewItems = append(viewItems,
		mygo.Separator(),
		&mygo.MenuItem{Role: mygo.RoleResetZoom},
		&mygo.MenuItem{Role: mygo.RoleZoomIn},
		&mygo.MenuItem{Role: mygo.RoleZoomOut},
		mygo.Separator(),
		&mygo.MenuItem{Role: mygo.RoleToggleFullScreen},
	)

	return mygo.NewMenu([]*mygo.MenuItem{
		{Role: mygo.RoleAppMenu},
		{
			Label:   msgs.MenuFile(),
			Submenu: fileItems,
		},
		// The role supplies the items; the title is ours because mygo's built-in
		// menu catalog lacks some UI languages (de) and would show English.
		{Role: mygo.RoleEditMenu, Label: msgs.MenuEdit()},
		{
			Label:   msgs.MenuView(),
			Submenu: viewItems,
		},
		{Role: mygo.RoleWindowMenu, Label: msgs.MenuWindow()},
	})
}

func newMenuItemFromAction(
	ctx context.Context,
	msgs locales.Messages,
	rt *DesktopRuntime,
	emitAction func(string),
	b actions.ResolvedBinding,
	accelerator string,
) *mygo.MenuItem {
	id := b.Def.ID
	return &mygo.MenuItem{
		ID:          id,
		Label:       menuLabelForKey(msgs, b.Def.MenuLabelKey),
		Accelerator: accelerator,
		Disabled:    rt != nil && rt.SetupPending() && libraryDependentAction(id),
		Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
			dispatchMenuAction(ctx, rt, emitAction, id)
		},
	}
}

// libraryDependentAction reports whether a menu action needs an open library
// and so stays disabled while the first-run wizard is pending.
func libraryDependentAction(id string) bool {
	switch id {
	case "cite.quickPaste", "cite.copyBibtex", "file.import.files", "file.import.folder",
		"file.import.zotero", "import.open", "palette.toggle":
		return true
	}
	return false
}

func resolvedMenuAccelerator(b actions.ResolvedBinding) string {
	if b.Unbound {
		return ""
	}
	return b.Shortcut
}

func dispatchMenuAction(ctx context.Context, rt *DesktopRuntime, emitAction func(string), actionID string) {
	emit := func(id string) {
		if emitAction != nil {
			emitAction(id)
		}
	}
	if rt != nil && rt.SetupPending() && libraryDependentAction(actionID) {
		return
	}
	switch actionID {
	case "cite.quickPaste":
		if rt != nil {
			if qp := rt.QuickPaste(); qp != nil {
				qp.Toggle()
				return
			}
		}
		focusOrOpenMainWindow()
		emit(actionID)
	case "file.import.files":
		hasMain := currentMainWindow() != nil
		focusOrOpenMainWindow()
		if hasMain && mygo.App.IsReady() {
			emit(actionID)
			return
		}
		go runImportFilesDialog(ctx, rt)
	case "file.import.folder":
		hasMain := currentMainWindow() != nil
		focusOrOpenMainWindow()
		if hasMain && mygo.App.IsReady() {
			emit(actionID)
			return
		}
		go runImportFolderDialog(ctx, rt)
	default:
		focusOrOpenMainWindow()
		emit(actionID)
	}
}

func menuLabelForKey(msgs locales.Messages, key string) string {
	switch key {
	case "menuImportFiles":
		return msgs.MenuImportFiles()
	case "menuImportFolder":
		return msgs.MenuImportFolder()
	case "menuImportZotero":
		return msgs.MenuImportZotero()
	case "menuSettings":
		return msgs.MenuSettings()
	case "cmdkTitle":
		return msgs.CmdkTitle()
	case "quickPasteTitle":
		return msgs.QuickPasteTitle()
	case "cmdkActionQuickCite":
		return msgs.CmdkActionQuickCite()
	case "cmdkActionImport":
		return msgs.CmdkActionImport()
	case "navCollapseRail":
		return msgs.NavCollapseRail()
	case "cmdkActionThemeCycle":
		return msgs.CmdkActionThemeCycle()
	default:
		return key
	}
}

func installAppMenuWith(ctx context.Context, rt *DesktopRuntime, emitAction func(string)) {
	mygo.App.SetMenu(buildAppMenu(ctx, rt, emitAction))
}

func installAppMenuForLocale(ctx context.Context, locale string, rt *DesktopRuntime, emitAction func(string)) {
	mygo.App.SetMenu(buildAppMenuForLocale(ctx, locale, rt, emitAction))
}

func runImportFilesDialog(_ context.Context, rt *DesktopRuntime) {
	paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
		Title: locales.DialogPickFilesTitle(),
		Filters: []mygo.FileFilter{
			{
				Name:       locales.DialogFilterAllPapers(),
				Extensions: []string{"pdf", "bib", "bibtex", "ris", "enw", "json", "csl"},
				MIMETypes:  []string{"application/pdf"},
			},
			{
				Name:       locales.DialogFilterPdf(),
				Extensions: []string{"pdf"},
				MIMETypes:  []string{"application/pdf"},
			},
			{
				Name:       locales.DialogFilterBibliography(),
				Extensions: []string{"bib", "bibtex", "ris", "enw", "json", "csl"},
			},
		},
		Multiple: true,
	})
	if err != nil {
		log.Printf("armari: pick files from menu: %v", err)
		return
	}
	if rt != nil && len(paths) > 0 {
		rt.SubmitLaunchImport(paths)
	}
}

func runImportFolderDialog(_ context.Context, rt *DesktopRuntime) {
	paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
		Title:     locales.DialogPickFolderTitle(),
		Directory: true,
		Multiple:  false,
	})
	if err != nil {
		log.Printf("armari: pick folder from menu: %v", err)
		return
	}
	if rt != nil && len(paths) > 0 {
		rt.SubmitLaunchImport(paths)
	}
}
