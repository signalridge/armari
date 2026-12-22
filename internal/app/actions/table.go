package actions

import (
	"fmt"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/signalridge/armari/internal/domain/llm"
	"github.com/signalridge/armari/internal/platform/config"
)

// Scope identifies where an action's shortcut is active.
type Scope string

const (
	// ScopeGlobal registers a system-wide shortcut via mygo.GlobalShortcut.
	ScopeGlobal Scope = "global"
	// ScopeWindow is active anywhere inside the application window/menu bar.
	ScopeWindow Scope = "window"
	// ScopeLibrary is active in the main library workspace when non-editable.
	ScopeLibrary Scope = "library"
)

// Category groups actions in the command palette and settings view.
type Category string

const (
	CategoryNavigation Category = "navigation"
	CategoryPaper      Category = "paper"
	CategoryAgent      Category = "agent"
	CategoryImport     Category = "import"
	CategorySettings   Category = "settings"
	CategoryView       Category = "view"
)

// MenuGroup identifies the top-level native menu section for an action.
type MenuGroup string

const (
	MenuNone MenuGroup = ""
	MenuFile MenuGroup = "file"
	MenuView MenuGroup = "view"
)

// ActionDef describes one entry in the single UI action table (M-P-15).
type ActionDef struct {
	ID                  string
	DefaultShortcut     string
	Aliases             []string
	Category            Category
	Scope               Scope
	MenuGroup           MenuGroup
	MenuLabelKey        string
	TitleKey            string
	SubtitleKey         string
	InPalette           bool
	InShortcuts         bool
	RequiresDesktopHost bool
	RequiresSelection   bool
}

// Modifiers represents parsed keyboard modifier flags.
type Modifiers uint8

const (
	ModSuper Modifiers = 1 << iota
	ModCtrl
	ModAlt
	ModShift
)

// Accelerator is a parsed keyboard shortcut normalized for a target OS.
type Accelerator struct {
	Modifiers Modifiers
	Key       string
}

// Canonical returns a deterministic platform-resolved key string used for
// conflict detection (e.g. "Super+Shift+p", "Ctrl+k", "Up").
func (a Accelerator) Canonical() string {
	var parts []string
	if a.Modifiers&ModSuper != 0 {
		parts = append(parts, "Super")
	}
	if a.Modifiers&ModCtrl != 0 {
		parts = append(parts, "Ctrl")
	}
	if a.Modifiers&ModAlt != 0 {
		parts = append(parts, "Alt")
	}
	if a.Modifiers&ModShift != 0 {
		parts = append(parts, "Shift")
	}
	key := a.Key
	if len([]rune(key)) == 1 {
		key = strings.ToLower(key)
	}
	parts = append(parts, key)
	return strings.Join(parts, "+")
}

// MyGoStringFor formats the accelerator using OS-appropriate modifier names
// (Cmd on macOS/iOS, Win on Windows, Super on Linux) accepted by mygo.
func (a Accelerator) MyGoStringFor(goos string) string {
	var parts []string
	if a.Modifiers&ModSuper != 0 {
		switch goos {
		case "windows":
			parts = append(parts, "Win")
		case "darwin", "ios":
			parts = append(parts, "Cmd")
		default:
			parts = append(parts, "Super")
		}
	}
	if a.Modifiers&ModCtrl != 0 {
		parts = append(parts, "Ctrl")
	}
	if a.Modifiers&ModAlt != 0 {
		parts = append(parts, "Alt")
	}
	if a.Modifiers&ModShift != 0 {
		parts = append(parts, "Shift")
	}
	key := a.Key
	switch {
	case key == "+":
		key = "Plus"
	case len([]rune(key)) == 1:
		key = strings.ToUpper(key)
	}
	parts = append(parts, key)
	return strings.Join(parts, "+")
}

// Conflict describes two or more actions bound to the same effective shortcut.
type Conflict struct {
	CanonicalShortcut string   `json:"canonicalShortcut"`
	Shortcut          string   `json:"shortcut"`
	ActionIDs         []string `json:"actionIds"`
	Reason            string   `json:"reason"`
}

// Warning describes a non-fatal keymap override problem (e.g. unknown action ID).
type Warning struct {
	ActionID string `json:"actionId"`
	Code     string `json:"code"`
	Message  string `json:"message"`
}

// ResolvedBinding holds the effective shortcut state for a single action.
type ResolvedBinding struct {
	Def        ActionDef
	Shortcut   string
	Canonical  string
	Overridden bool
	Unbound    bool
}

// Resolution is the result of applying ui.keymap overrides onto the action table.
type Resolution struct {
	Ordered   []ResolvedBinding
	ByID      map[string]ResolvedBinding
	Conflicts []Conflict
	Warnings  []Warning
}

// AcceleratorFor returns the effective mygo-compatible accelerator for id, or "".
func (r Resolution) AcceleratorFor(id string) string {
	b, ok := r.ByID[id]
	if !ok || b.Unbound || b.Shortcut == "" {
		return ""
	}
	return b.Shortcut
}

var actionTable = []ActionDef{
	{
		ID:              "palette.toggle",
		DefaultShortcut: "CmdOrCtrl+K",
		Category:        CategoryNavigation,
		Scope:           ScopeWindow,
		MenuGroup:       MenuView,
		MenuLabelKey:    "cmdkTitle",
		TitleKey:        "cmdkTitle",
		SubtitleKey:     "cmdTriggerPlaceholder",
		InPalette:       false,
		InShortcuts:     true,
	},
	{
		ID:              "cite.quickPaste",
		DefaultShortcut: "CmdOrCtrl+Shift+P",
		Category:        CategoryPaper,
		Scope:           ScopeGlobal,
		MenuGroup:       MenuFile,
		MenuLabelKey:    "quickPasteTitle",
		TitleKey:        "quickPasteTitle",
		SubtitleKey:     "quickPasteShortcutTip",
		InPalette:       true,
		InShortcuts:     true,
	},
	{
		ID:                "agent.copyContext",
		DefaultShortcut:   "CmdOrCtrl+Shift+A",
		Category:          CategoryAgent,
		Scope:             ScopeWindow,
		TitleKey:          "cmdkActionCopyAgentDefault",
		SubtitleKey:       "cmdkActionCopyAgentSub",
		InPalette:         true,
		InShortcuts:       true,
		RequiresSelection: true,
	},
	{
		ID:              "agent.mcpInfo",
		DefaultShortcut: "CmdOrCtrl+Shift+M",
		Category:        CategoryAgent,
		Scope:           ScopeWindow,
		TitleKey:        "cmdkActionMcpInfo",
		SubtitleKey:     "cmdkActionMcpInfoSub",
		InPalette:       true,
		InShortcuts:     true,
	},
	{
		ID:                "cite.copyBibtex",
		DefaultShortcut:   "CmdOrCtrl+Shift+C",
		Category:          CategoryPaper,
		Scope:             ScopeWindow,
		MenuGroup:         MenuFile,
		MenuLabelKey:      "cmdkActionQuickCite",
		TitleKey:          "cmdkActionQuickCite",
		InPalette:         true,
		InShortcuts:       true,
		RequiresSelection: true,
	},
	{
		ID:                  "file.import.files",
		DefaultShortcut:     "CmdOrCtrl+O",
		Category:            CategoryImport,
		Scope:               ScopeWindow,
		MenuGroup:           MenuFile,
		MenuLabelKey:        "menuImportFiles",
		TitleKey:            "menuImportFiles",
		InPalette:           true,
		InShortcuts:         true,
		RequiresDesktopHost: true,
	},
	{
		ID:                  "file.import.folder",
		DefaultShortcut:     "CmdOrCtrl+Shift+O",
		Category:            CategoryImport,
		Scope:               ScopeWindow,
		MenuGroup:           MenuFile,
		MenuLabelKey:        "menuImportFolder",
		TitleKey:            "menuImportFolder",
		InPalette:           true,
		InShortcuts:         true,
		RequiresDesktopHost: true,
	},
	{
		ID:           "file.import.zotero",
		Category:     CategoryImport,
		Scope:        ScopeWindow,
		MenuGroup:    MenuFile,
		MenuLabelKey: "menuImportZotero",
		TitleKey:     "menuImportZotero",
		InPalette:    true,
		InShortcuts:  false,
	},
	{
		ID:              "import.open",
		DefaultShortcut: "CmdOrCtrl+I",
		Category:        CategoryImport,
		Scope:           ScopeWindow,
		MenuGroup:       MenuFile,
		MenuLabelKey:    "cmdkActionImport",
		TitleKey:        "cmdkActionImport",
		InPalette:       true,
		InShortcuts:     true,
	},
	{
		ID:              "settings.open",
		DefaultShortcut: "CmdOrCtrl+,",
		Category:        CategorySettings,
		Scope:           ScopeWindow,
		MenuGroup:       MenuFile,
		MenuLabelKey:    "menuSettings",
		TitleKey:        "navSettings",
		InPalette:       true,
		InShortcuts:     true,
	},
	{
		ID:              "sidebar.toggle",
		DefaultShortcut: "CmdOrCtrl+\\",
		Category:        CategoryView,
		Scope:           ScopeWindow,
		MenuGroup:       MenuView,
		MenuLabelKey:    "navCollapseRail",
		TitleKey:        "navCollapseRail",
		InPalette:       true,
		InShortcuts:     true,
	},
	{
		ID:              "theme.cycle",
		DefaultShortcut: "",
		Category:        CategoryView,
		Scope:           ScopeWindow,
		MenuGroup:       MenuView,
		MenuLabelKey:    "cmdkActionThemeCycle",
		TitleKey:        "cmdkActionThemeCycle",
		InPalette:       true,
		InShortcuts:     true,
	},
	{
		ID:              "library.next",
		DefaultShortcut: "J",
		Aliases:         []string{"Down"},
		Category:        CategoryPaper,
		Scope:           ScopeLibrary,
		TitleKey:        "cmdkActionNextPaper",
		InPalette:       true,
		InShortcuts:     true,
	},
	{
		ID:              "library.prev",
		DefaultShortcut: "K",
		Aliases:         []string{"Up"},
		Category:        CategoryPaper,
		Scope:           ScopeLibrary,
		TitleKey:        "cmdkActionPrevPaper",
		InPalette:       true,
		InShortcuts:     true,
	},
	{
		ID:                "library.openReader",
		DefaultShortcut:   "Enter",
		Category:          CategoryPaper,
		Scope:             ScopeLibrary,
		TitleKey:          "cmdkActionOpenReader",
		InPalette:         true,
		InShortcuts:       true,
		RequiresSelection: true,
	},
	{
		ID:              "library.extendNext",
		DefaultShortcut: "Shift+J",
		Aliases:         []string{"Shift+Down"},
		Category:        CategoryPaper,
		Scope:           ScopeLibrary,
		TitleKey:        "cmdkActionExtendNextPaper",
		InPalette:       false,
		InShortcuts:     true,
	},
	{
		ID:              "library.extendPrev",
		DefaultShortcut: "Shift+K",
		Aliases:         []string{"Shift+Up"},
		Category:        CategoryPaper,
		Scope:           ScopeLibrary,
		TitleKey:        "cmdkActionExtendPrevPaper",
		InPalette:       false,
		InShortcuts:     true,
	},
	{
		ID:              "library.selectAll",
		DefaultShortcut: "CmdOrCtrl+A",
		Category:        CategoryPaper,
		Scope:           ScopeLibrary,
		TitleKey:        "cmdkActionSelectAllPapers",
		InPalette:       true,
		InShortcuts:     true,
	},
	{
		ID:                "library.toggleFlag",
		DefaultShortcut:   "F",
		Category:          CategoryPaper,
		Scope:             ScopeLibrary,
		TitleKey:          "cmdkActionToggleFlag",
		InPalette:         true,
		InShortcuts:       true,
		RequiresSelection: true,
	},
	{
		ID:                "library.editMetadata",
		DefaultShortcut:   "E",
		Category:          CategoryPaper,
		Scope:             ScopeLibrary,
		TitleKey:          "cmdkActionEditMetadata",
		InPalette:         true,
		InShortcuts:       true,
		RequiresSelection: true,
	},
	{
		ID:                "library.moveToTrash",
		DefaultShortcut:   "Delete",
		Aliases:           []string{"Backspace"},
		Category:          CategoryPaper,
		Scope:             ScopeLibrary,
		TitleKey:          "cmdkActionMoveToTrash",
		InPalette:         true,
		InShortcuts:       true,
		RequiresSelection: true,
	},
	{
		ID:              "overlay.escape",
		DefaultShortcut: "Escape",
		Category:        CategoryNavigation,
		Scope:           ScopeWindow,
		TitleKey:        "dismissBtn",
		InPalette:       false,
		InShortcuts:     false,
	},
}

// Table returns a deep copy of the authoritative UI action table in declaration order.
func Table() []ActionDef {
	out := make([]ActionDef, len(actionTable))
	for i, a := range actionTable {
		a.Aliases = slices.Clone(a.Aliases)
		out[i] = a
	}
	return out
}

// ByID looks up an action definition by its canonical ID.
func ByID(id string) (ActionDef, bool) {
	for _, a := range actionTable {
		if a.ID == id {
			a.Aliases = slices.Clone(a.Aliases)
			return a, true
		}
	}
	return ActionDef{}, false
}

var namedKeys = map[string]string{
	"plus":               "+",
	"space":              "Space",
	" ":                  "Space",
	"tab":                "Tab",
	"capslock":           "CapsLock",
	"numlock":            "NumLock",
	"scrolllock":         "ScrollLock",
	"backspace":          "Backspace",
	"delete":             "Delete",
	"del":                "Delete",
	"insert":             "Insert",
	"ins":                "Insert",
	"return":             "Enter",
	"enter":              "Enter",
	"up":                 "Up",
	"arrowup":            "Up",
	"down":               "Down",
	"arrowdown":          "Down",
	"left":               "Left",
	"arrowleft":          "Left",
	"right":              "Right",
	"arrowright":         "Right",
	"home":               "Home",
	"end":                "End",
	"pageup":             "PageUp",
	"pagedown":           "PageDown",
	"escape":             "Escape",
	"esc":                "Escape",
	"volumeup":           "VolumeUp",
	"volumedown":         "VolumeDown",
	"volumemute":         "VolumeMute",
	"medianexttrack":     "MediaNextTrack",
	"mediaprevioustrack": "MediaPreviousTrack",
	"mediastop":          "MediaStop",
	"mediaplaypause":     "MediaPlayPause",
	"printscreen":        "PrintScreen",
	"numdec":             "NumDec",
	"numadd":             "NumAdd",
	"numsub":             "NumSub",
	"nummult":            "NumMult",
	"numdiv":             "NumDiv",
}

// ParseAccelerator parses a keyboard accelerator (such as "CmdOrCtrl+Shift+P"
// or "ArrowDown") and normalizes modifiers for goos.
func ParseAccelerator(raw, goos string) (Accelerator, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return Accelerator{}, fmt.Errorf("empty accelerator")
	}
	parts := splitAcceleratorParts(trimmed)
	var acc Accelerator
	for i, part := range parts {
		p := strings.TrimSpace(part)
		if p == "" {
			return Accelerator{}, fmt.Errorf("invalid accelerator %q", raw)
		}
		last := i == len(parts)-1
		if !last {
			m, ok := parseModifier(p, goos)
			if !ok {
				return Accelerator{}, fmt.Errorf("unknown modifier %q in %q", p, raw)
			}
			acc.Modifiers |= m
			continue
		}
		key, err := parseKeyName(p)
		if err != nil {
			return Accelerator{}, fmt.Errorf("%w in %q", err, raw)
		}
		acc.Key = key
	}
	return acc, nil
}

func splitAcceleratorParts(s string) []string {
	parts := strings.Split(s, "+")
	if strings.HasSuffix(s, "++") {
		parts = append(parts[:len(parts)-2], "+")
	} else if s == "+" {
		parts = []string{"+"}
	}
	return parts
}

func parseModifier(p, goos string) (Modifiers, bool) {
	switch strings.ToLower(p) {
	case "command", "cmd", "super", "meta", "win":
		return ModSuper, true
	case "control", "ctrl":
		return ModCtrl, true
	case "commandorcontrol", "cmdorctrl", "mod":
		if goos == "darwin" || goos == "ios" {
			return ModSuper, true
		}
		return ModCtrl, true
	case "alt", "option", "altgr":
		return ModAlt, true
	case "shift":
		return ModShift, true
	default:
		return 0, false
	}
}

func parseKeyName(p string) (string, error) {
	lower := strings.ToLower(p)
	if k, ok := namedKeys[lower]; ok {
		return k, nil
	}
	if len([]rune(p)) == 1 {
		return strings.ToLower(p), nil
	}
	if strings.HasPrefix(lower, "f") && len(lower) >= 2 {
		if n, err := strconv.Atoi(lower[1:]); err == nil && n >= 1 && n <= 24 && strconv.Itoa(n) == lower[1:] {
			return fmt.Sprintf("F%d", n), nil
		}
	}
	if strings.HasPrefix(lower, "num") && len(lower) == 4 && lower[3] >= '0' && lower[3] <= '9' {
		return "Num" + lower[3:], nil
	}
	return "", fmt.Errorf("unknown key %q", p)
}

// Resolve applies ui.keymap overrides onto the single action table for goos
// and detects cross-action conflicts (override-vs-override, override-vs-default,
// alias collisions) as well as unknown action IDs and invalid accelerator syntax.
func Resolve(overrides map[string]string, goos string) Resolution {
	if goos == "" {
		goos = runtime.GOOS
	}
	res := Resolution{
		Ordered: make([]ResolvedBinding, 0, len(actionTable)),
		ByID:    make(map[string]ResolvedBinding, len(actionTable)),
	}

	knownIDs := make(map[string]bool, len(actionTable))
	for _, def := range actionTable {
		knownIDs[def.ID] = true
	}

	overrideKeys := make([]string, 0, len(overrides))
	for id := range overrides {
		overrideKeys = append(overrideKeys, id)
	}
	slices.Sort(overrideKeys)

	for _, id := range overrideKeys {
		if !knownIDs[id] {
			res.Warnings = append(res.Warnings, Warning{
				ActionID: id,
				Code:     "unknownAction",
				Message:  fmt.Sprintf("unknown action id %q in ui.keymap", id),
			})
		}
	}

	type keyClaim struct {
		actionID string
		display  string
	}
	claims := make(map[string][]keyClaim)

	for _, def := range actionTable {
		raw := def.DefaultShortcut
		overridden := false
		unbound := false
		if ov, ok := overrides[def.ID]; ok {
			overridden = true
			trimmed := strings.TrimSpace(ov)
			if trimmed == "" || strings.EqualFold(trimmed, "none") || strings.EqualFold(trimmed, "unbound") {
				raw = ""
				unbound = true
			} else {
				raw = trimmed
			}
		}

		binding := ResolvedBinding{
			Def:        def,
			Overridden: overridden,
			Unbound:    unbound || strings.TrimSpace(raw) == "",
		}
		if raw != "" {
			acc, err := ParseAccelerator(raw, goos)
			if err != nil {
				res.Warnings = append(res.Warnings, Warning{
					ActionID: def.ID,
					Code:     "invalidShortcut",
					Message:  fmt.Sprintf("action %q invalid shortcut %q: %v", def.ID, raw, err),
				})
				if overridden && def.DefaultShortcut != "" {
					if defAcc, derr := ParseAccelerator(def.DefaultShortcut, goos); derr == nil {
						binding.Shortcut = def.DefaultShortcut
						binding.Canonical = defAcc.Canonical()
						binding.Unbound = false
						claims[binding.Canonical] = append(claims[binding.Canonical], keyClaim{
							actionID: def.ID,
							display:  def.DefaultShortcut,
						})
					}
				}
			} else {
				binding.Shortcut = raw
				if overridden {
					binding.Shortcut = acc.MyGoStringFor(goos)
				}
				binding.Canonical = acc.Canonical()
				claims[binding.Canonical] = append(claims[binding.Canonical], keyClaim{
					actionID: def.ID,
					display:  binding.Shortcut,
				})
			}
		}

		for _, alias := range def.Aliases {
			acc, err := ParseAccelerator(alias, goos)
			if err != nil {
				continue
			}
			canon := acc.Canonical()
			claims[canon] = append(claims[canon], keyClaim{
				actionID: def.ID,
				display:  alias,
			})
		}

		res.Ordered = append(res.Ordered, binding)
		res.ByID[def.ID] = binding
	}

	canonKeys := make([]string, 0, len(claims))
	for k := range claims {
		canonKeys = append(canonKeys, k)
	}
	slices.Sort(canonKeys)

	for _, canon := range canonKeys {
		list := claims[canon]
		// Deduplicate claims from the same action (e.g. primary == alias).
		seen := make(map[string]bool, len(list))
		var ids []string
		for _, c := range list {
			if !seen[c.actionID] {
				seen[c.actionID] = true
				ids = append(ids, c.actionID)
			}
		}
		if len(ids) > 1 {
			res.Conflicts = append(res.Conflicts, Conflict{
				CanonicalShortcut: canon,
				Shortcut:          list[0].display,
				ActionIDs:         ids,
				Reason:            fmt.Sprintf("shortcut %q is bound to multiple actions: %s", list[0].display, strings.Join(ids, ", ")),
			})
		}
	}

	return res
}

// ValidateConfig validates cfg.UI.Keymap against the single action table for
// runtime.GOOS, returning config.ErrInvalidValue on unknown action IDs,
// invalid accelerators, or conflicts (including conflicts with default keys).
func ValidateConfig(cfg config.Config) error {
	if err := ValidateKeymapForOS(cfg.UI.Keymap, runtime.GOOS); err != nil {
		return err
	}
	return llm.ValidateServiceConfig(cfg.Services)
}

// ValidateKeymapForOS validates overrides for a specific GOOS.
func ValidateKeymapForOS(overrides map[string]string, goos string) error {
	if len(overrides) == 0 {
		return nil
	}
	res := Resolve(overrides, goos)
	for _, w := range res.Warnings {
		return fmt.Errorf("%w: %s", config.ErrInvalidValue, w.Message)
	}
	if len(res.Conflicts) > 0 {
		return fmt.Errorf("%w: %s", config.ErrInvalidValue, res.Conflicts[0].Reason)
	}
	return nil
}
