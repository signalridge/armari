import ApplicationServices
import Cocoa
import Foundation

let bundleID = "com.signalridge.armari"

func fail(_ msg: String) -> Never {
    fputs("axctl error: \(msg)\n", stderr)
    exit(1)
}

func findApp() -> NSRunningApplication {
    let apps = NSRunningApplication.runningApplications(withBundleIdentifier: bundleID)
    if let first = apps.first {
        return first
    }
    fail("no running application with bundle id \(bundleID)")
}

func appElement() -> (NSRunningApplication, AXUIElement) {
    let app = findApp()
    return (app, AXUIElementCreateApplication(app.processIdentifier))
}

func axAttr(_ el: AXUIElement, _ attr: String) -> CFTypeRef? {
    var val: CFTypeRef?
    let err = AXUIElementCopyAttributeValue(el, attr as CFString, &val)
    if err == .success { return val }
    return nil
}

func axString(_ el: AXUIElement, _ attr: String) -> String? {
    guard let v = axAttr(el, attr) else { return nil }
    if let s = v as? String { return s }
    if let n = v as? NSNumber { return n.stringValue }
    return nil
}

func axFrame(_ el: AXUIElement) -> CGRect? {
    guard let posVal = axAttr(el, kAXPositionAttribute),
          let sizeVal = axAttr(el, kAXSizeAttribute)
    else { return nil }
    var pt = CGPoint.zero
    var sz = CGSize.zero
    guard AXValueGetValue(posVal as! AXValue, .cgPoint, &pt),
          AXValueGetValue(sizeVal as! AXValue, .cgSize, &sz)
    else { return nil }
    return CGRect(origin: pt, size: sz)
}

func axChildren(_ el: AXUIElement) -> [AXUIElement] {
    var out: [AXUIElement] = []
    if let kids = axAttr(el, kAXChildrenAttribute) as? [AXUIElement] {
        out.append(contentsOf: kids)
    }
    // Also check windows/sheets if on app/window
    if let sheets = axAttr(el, "AXSheets") as? [AXUIElement] {
        for s in sheets where !out.contains(where: { CFEqual($0, s) }) {
            out.append(s)
        }
    }
    return out
}

func flatten(_ root: AXUIElement, maxDepth: Int = 40) -> [(depth: Int, el: AXUIElement)] {
    var res: [(Int, AXUIElement)] = []
    func walk(_ el: AXUIElement, _ depth: Int) {
        if depth > maxDepth { return }
        res.append((depth, el))
        for child in axChildren(el) {
            walk(child, depth + 1)
        }
    }
    walk(root, 0)
    return res
}

func describe(_ el: AXUIElement) -> String {
    let role = axString(el, kAXRoleAttribute) ?? "?"
    let sub = axString(el, kAXSubroleAttribute)
    let title = axString(el, kAXTitleAttribute)
    let desc = axString(el, kAXDescriptionAttribute)
    let val = axString(el, kAXValueAttribute)
    let ident = axString(el, kAXIdentifierAttribute)
    let focused = (axAttr(el, kAXFocusedAttribute) as? Bool) ?? false
    let enabled = (axAttr(el, kAXEnabledAttribute) as? Bool)
    var parts = [role]
    if let sub { parts.append("sub=\(sub)") }
    if let ident, !ident.isEmpty { parts.append("id=\(ident.debugDescription)") }
    if let title, !title.isEmpty { parts.append("title=\(title.debugDescription)") }
    if let desc, !desc.isEmpty { parts.append("desc=\(desc.debugDescription)") }
    if let val, !val.isEmpty {
        let short = val.count > 80 ? String(val.prefix(80)) + "..." : val
        parts.append("val=\(short.debugDescription)")
    }
    if let f = axFrame(el) {
        parts.append(String(format: "frame=(%.0f,%.0f,%.0f,%.0f)", f.origin.x, f.origin.y, f.size.width, f.size.height))
    }
    if focused { parts.append("FOCUSED") }
    if let enabled, !enabled { parts.append("DISABLED") }
    return parts.joined(separator: " ")
}

func elementText(_ el: AXUIElement) -> String {
    let fields = [
        axString(el, kAXTitleAttribute),
        axString(el, kAXDescriptionAttribute),
        axString(el, kAXValueAttribute),
        axString(el, kAXIdentifierAttribute),
    ]
    return fields.compactMap { $0 }.joined(separator: " | ")
}

func matchElement(_ root: AXUIElement, role: String?, match: String?, exact: Bool, index: Int) -> AXUIElement? {
    var matches: [AXUIElement] = []
    for (_, el) in flatten(root) {
        let r = axString(el, kAXRoleAttribute) ?? ""
        if let role, !role.isEmpty, r != role { continue }
        if let match, !match.isEmpty {
            let candidates = [
                axString(el, kAXTitleAttribute),
                axString(el, kAXDescriptionAttribute),
                axString(el, kAXValueAttribute),
                axString(el, kAXIdentifierAttribute),
            ].compactMap { $0 }
            let ok = exact
                ? candidates.contains(where: { $0 == match })
                : candidates.contains(where: { $0.localizedCaseInsensitiveContains(match) })
            if !ok { continue }
        }
        matches.append(el)
    }
    guard index >= 0 && index < matches.count else { return nil }
    return matches[index]
}

func postClick(at pt: CGPoint, doubleClick: Bool = false) {
    let src = CGEventSource(stateID: .hidSystemState)
    let move = CGEvent(mouseEventSource: src, mouseType: .mouseMoved, mouseCursorPosition: pt, mouseButton: .left)
    move?.post(tap: .cghidEventTap)
    usleep(30_000)

    for clickNum in 1...(doubleClick ? 2 : 1) {
        let down = CGEvent(mouseEventSource: src, mouseType: .leftMouseDown, mouseCursorPosition: pt, mouseButton: .left)
        let up = CGEvent(mouseEventSource: src, mouseType: .leftMouseUp, mouseCursorPosition: pt, mouseButton: .left)
        down?.setIntegerValueField(.mouseEventClickState, value: Int64(clickNum))
        up?.setIntegerValueField(.mouseEventClickState, value: Int64(clickNum))
        down?.post(tap: .cghidEventTap)
        usleep(40_000)
        up?.post(tap: .cghidEventTap)
        if doubleClick && clickNum == 1 {
            usleep(60_000)
        }
    }
}

func postDrag(from p1: CGPoint, to p2: CGPoint) {
    let src = CGEventSource(stateID: .hidSystemState)
    CGEvent(mouseEventSource: src, mouseType: .mouseMoved, mouseCursorPosition: p1, mouseButton: .left)?.post(tap: .cghidEventTap)
    usleep(40_000)
    CGEvent(mouseEventSource: src, mouseType: .leftMouseDown, mouseCursorPosition: p1, mouseButton: .left)?.post(tap: .cghidEventTap)
    usleep(80_000)
    let steps = 16
    for i in 1...steps {
        let t = CGFloat(i) / CGFloat(steps)
        let cur = CGPoint(x: p1.x + (p2.x - p1.x) * t, y: p1.y + (p2.y - p1.y) * t)
        CGEvent(mouseEventSource: src, mouseType: .leftMouseDragged, mouseCursorPosition: cur, mouseButton: .left)?.post(tap: .cghidEventTap)
        usleep(18_000)
    }
    usleep(60_000)
    CGEvent(mouseEventSource: src, mouseType: .leftMouseUp, mouseCursorPosition: p2, mouseButton: .left)?.post(tap: .cghidEventTap)
}

let keyMap: [String: CGKeyCode] = [
    "a": 0, "s": 1, "d": 2, "f": 3, "h": 4, "g": 5, "z": 6, "x": 7, "c": 8, "v": 9,
    "b": 11, "q": 12, "w": 13, "e": 14, "r": 15, "y": 16, "t": 17, "1": 18, "2": 19,
    "3": 20, "4": 21, "6": 22, "5": 23, "=": 24, "9": 25, "7": 26, "-": 27, "8": 28,
    "0": 29, "]": 30, "o": 31, "u": 32, "[": 33, "i": 34, "p": 35, "return": 36, "enter": 36,
    "l": 37, "j": 38, "'": 39, "k": 40, ";": 41, "\\": 42, ",": 43, "/": 44, "n": 45,
    "m": 46, ".": 47, "tab": 48, "space": 49, "`": 50, "delete": 51, "backspace": 51,
    "escape": 53, "esc": 53, "left": 123, "right": 124, "down": 125, "up": 126,
]

func postKey(_ keyName: String, flags: CGEventFlags) {
    guard let code = keyMap[keyName.lowercased()] else {
        fail("unknown key: \(keyName)")
    }
    let src = CGEventSource(stateID: .hidSystemState)
    let down = CGEvent(keyboardEventSource: src, virtualKey: code, keyDown: true)
    let up = CGEvent(keyboardEventSource: src, virtualKey: code, keyDown: false)
    down?.flags = flags
    up?.flags = flags
    down?.post(tap: .cghidEventTap)
    usleep(30_000)
    up?.post(tap: .cghidEventTap)
}

func pasteText(_ text: String) {
    let pb = NSPasteboard.general
    pb.clearContents()
    pb.setString(text, forType: .string)
    usleep(50_000)
    postKey("v", flags: .maskCommand)
}

func captureWindow(pid: pid_t, outPath: String, includeAll: Bool) {
    guard let infoList = CGWindowListCopyWindowInfo([.optionOnScreenOnly, .excludeDesktopElements], kCGNullWindowID) as? [[String: Any]] else {
        fail("cannot list CGWindows")
    }
    var windows: [(id: CGWindowID, layer: Int, bounds: CGRect, title: String)] = []
    for info in infoList {
        guard let ownerPID = info[kCGWindowOwnerPID as String] as? pid_t, ownerPID == pid,
              let wid = info[kCGWindowNumber as String] as? CGWindowID,
              let boundsDict = info[kCGWindowBounds as String] as? [String: Any],
              let rect = CGRect(dictionaryRepresentation: boundsDict as CFDictionary)
        else { continue }
        let layer = (info[kCGWindowLayer as String] as? Int) ?? 0
        let title = (info[kCGWindowName as String] as? String) ?? ""
        if rect.width >= 50 && rect.height >= 50 && layer == 0 {
            windows.append((wid, layer, rect, title))
        }
    }
    guard !windows.isEmpty else {
        fail("no on-screen windows found for pid \(pid)")
    }

    let proc = Process()
    proc.executableURL = URL(fileURLWithPath: "/usr/sbin/screencapture")
    if includeAll && windows.count > 1 {
        // Compute union rect of all app windows (e.g. main window + open panel / sheet)
        var unionRect = windows[0].bounds
        for w in windows.dropFirst() {
            unionRect = unionRect.union(w.bounds)
        }
        let region = String(format: "%.0f,%.0f,%.0f,%.0f", unionRect.origin.x, unionRect.origin.y, unionRect.size.width, unionRect.size.height)
        proc.arguments = ["-x", "-R", region, outPath]
    } else {
        proc.arguments = ["-x", "-l", String(windows[0].id), outPath]
    }
    try? proc.run()
    proc.waitUntilExit()
    if proc.terminationStatus != 0 {
        fail("screencapture exited with \(proc.terminationStatus)")
    }
}

func activateApp(_ app: NSRunningApplication) {
    app.activate(options: [.activateAllWindows])
    usleep(120_000)
}

func runShell(_ launchPath: String, _ args: [String]) -> String {
    let p = Process()
    p.executableURL = URL(fileURLWithPath: launchPath)
    p.arguments = args
    let pipe = Pipe()
    p.standardOutput = pipe
    p.standardError = pipe
    try? p.run()
    let data = pipe.fileHandleForReading.readDataToEndOfFile()
    p.waitUntilExit()
    return String(data: data, encoding: .utf8) ?? ""
}

let args = Array(CommandLine.arguments.dropFirst())
guard let cmd = args.first else {
    print("""
    Usage: axctl <command> [args]
      check-trust
      wait-interactive [--timeout SEC]
      dump [--max-depth N] [--menus]
      find-text <substr>
      press [--role R] --match S [--exact] [--index N]
      click-el [--role R] --match S [--exact] [--index N] [--dx N] [--dy N] [--double]
      click <x> <y> [--double]
      drag <x1> <y1> <x2> <y2>
      key <key> [--cmd] [--shift] [--alt] [--ctrl]
      paste <text>
      set-value [--role R] --match S --value V [--exact] [--index N]
      menu <menuTitle> <itemTitle>
      screenshot <out.png> [--include-sheets]
      rss
    """)
    exit(0)
}

func argVal(_ flag: String) -> String? {
    guard let idx = args.firstIndex(of: flag), idx + 1 < args.count else { return nil }
    return args[idx + 1]
}
func hasFlag(_ flag: String) -> Bool { args.contains(flag) }

switch cmd {
case "check-trust":
    print("AXIsProcessTrusted=\(AXIsProcessTrusted())")

case "wait-interactive":
    let timeoutSec = Double(argVal("--timeout") ?? "15") ?? 15.0
    let start = Date()
    while Date().timeIntervalSince(start) < timeoutSec {
        let apps = NSRunningApplication.runningApplications(withBundleIdentifier: bundleID)
        if let app = apps.first {
            let appEl = AXUIElementCreateApplication(app.processIdentifier)
            if let wins = axAttr(appEl, kAXWindowsAttribute) as? [AXUIElement], let win = wins.first {
                let nodes = flatten(win, maxDepth: 25)
                let webArea = nodes.first(where: { axString($0.el, kAXRoleAttribute) == "AXWebArea" })
                if let wa = webArea, !axChildren(wa.el).isEmpty {
                    let ms = Int(Date().timeIntervalSince(start) * 1000)
                    print("interactive_ms=\(ms) nodes=\(nodes.count)")
                    exit(0)
                }
            }
        }
        usleep(50_000)
    }
    fail("timed out waiting for interactive web area")

case "dump":
    let (_, appEl) = appElement()
    let maxDepth = Int(argVal("--max-depth") ?? "30") ?? 30
    if hasFlag("--menus"), let mb = axAttr(appEl, kAXMenuBarAttribute) {
        for (d, el) in flatten(mb as! AXUIElement, maxDepth: maxDepth) {
            print(String(repeating: "  ", count: d) + describe(el))
        }
    }
    let wins = (axAttr(appEl, kAXWindowsAttribute) as? [AXUIElement]) ?? []
    for (i, w) in wins.enumerated() {
        print("=== Window[\(i)] ===")
        for (d, el) in flatten(w, maxDepth: maxDepth) {
            print(String(repeating: "  ", count: d) + describe(el))
        }
    }

case "find-text":
    guard args.count >= 2 else { fail("find-text requires <substr>") }
    let substr = args[1]
    let (_, appEl) = appElement()
    let wins = (axAttr(appEl, kAXWindowsAttribute) as? [AXUIElement]) ?? []
    for (wi, w) in wins.enumerated() {
        for (_, el) in flatten(w, maxDepth: 40) {
            let txt = elementText(el)
            if txt.localizedCaseInsensitiveContains(substr) {
                print("[win \(wi)] \(describe(el))")
            }
        }
    }

case "press":
    let (app, appEl) = appElement()
    activateApp(app)
    let role = argVal("--role")
    let match = argVal("--match")
    let exact = hasFlag("--exact")
    let idx = Int(argVal("--index") ?? "0") ?? 0
    guard let el = matchElement(appEl, role: role, match: match, exact: exact, index: idx) else {
        fail("press: element not found role=\(role ?? "*") match=\(match ?? "*") idx=\(idx)")
    }
    let err = AXUIElementPerformAction(el, kAXPressAction as CFString)
    if err != .success {
        if let f = axFrame(el) {
            let center = CGPoint(x: f.midX, y: f.midY)
            postClick(at: center)
            print("fallback-clicked \(describe(el))")
        } else {
            fail("AXPress failed (\(err.rawValue)) and no frame for \(describe(el))")
        }
    } else {
        print("pressed \(describe(el))")
    }

case "click-el":
    let (app, appEl) = appElement()
    activateApp(app)
    let role = argVal("--role")
    let match = argVal("--match")
    let exact = hasFlag("--exact")
    let idx = Int(argVal("--index") ?? "0") ?? 0
    let dx = CGFloat(Double(argVal("--dx") ?? "0") ?? 0)
    let dy = CGFloat(Double(argVal("--dy") ?? "0") ?? 0)
    guard let el = matchElement(appEl, role: role, match: match, exact: exact, index: idx) else {
        fail("click-el: element not found role=\(role ?? "*") match=\(match ?? "*") idx=\(idx)")
    }
    guard let f = axFrame(el) else {
        fail("click-el: no frame for \(describe(el))")
    }
    let pt = CGPoint(x: f.midX + dx, y: f.midY + dy)
    postClick(at: pt, doubleClick: hasFlag("--double"))
    print("clicked (\(Int(pt.x)),\(Int(pt.y))) on \(describe(el))")

case "click":
    guard args.count >= 3, let x = Double(args[1]), let y = Double(args[2]) else {
        fail("click requires <x> <y>")
    }
    let (app, _) = appElement()
    activateApp(app)
    postClick(at: CGPoint(x: x, y: y), doubleClick: hasFlag("--double"))
    print("clicked (\(Int(x)),\(Int(y)))")

case "drag":
    guard args.count >= 5,
          let x1 = Double(args[1]), let y1 = Double(args[2]),
          let x2 = Double(args[3]), let y2 = Double(args[4])
    else { fail("drag requires <x1> <y1> <x2> <y2>") }
    let (app, _) = appElement()
    activateApp(app)
    postDrag(from: CGPoint(x: x1, y: y1), to: CGPoint(x: x2, y: y2))
    print("dragged (\(Int(x1)),\(Int(y1))) -> (\(Int(x2)),\(Int(y2)))")

case "key":
    guard args.count >= 2 else { fail("key requires <key>") }
    let (app, _) = appElement()
    activateApp(app)
    var flags: CGEventFlags = []
    if hasFlag("--cmd") { flags.insert(.maskCommand) }
    if hasFlag("--shift") { flags.insert(.maskShift) }
    if hasFlag("--alt") { flags.insert(.maskAlternate) }
    if hasFlag("--ctrl") { flags.insert(.maskControl) }
    postKey(args[1], flags: flags)
    print("key \(args[1])")

case "paste":
    guard args.count >= 2 else { fail("paste requires <text>") }
    let (app, _) = appElement()
    activateApp(app)
    pasteText(args[1])
    print("pasted \(args[1].count) chars")

case "set-value":
    let (app, appEl) = appElement()
    activateApp(app)
    let role = argVal("--role")
    let match = argVal("--match")
    let value = argVal("--value") ?? ""
    let exact = hasFlag("--exact")
    let idx = Int(argVal("--index") ?? "0") ?? 0
    guard let el = matchElement(appEl, role: role, match: match, exact: exact, index: idx) else {
        fail("set-value: element not found role=\(role ?? "*") match=\(match ?? "*") idx=\(idx)")
    }
    _ = AXUIElementSetAttributeValue(el, kAXFocusedAttribute as CFString, kCFBooleanTrue)
    if let f = axFrame(el) {
        postClick(at: CGPoint(x: f.midX, y: f.midY))
        usleep(60_000)
    }
    postKey("a", flags: .maskCommand)
    usleep(40_000)
    if value.isEmpty {
        postKey("delete", flags: [])
    } else {
        pasteText(value)
    }
    print("set-value on \(describe(el))")

case "menu":
    guard args.count >= 3 else { fail("menu requires <menuTitle> <itemTitle>") }
    let menuTitle = args[1]
    let itemTitle = args[2]
    let (app, appEl) = appElement()
    activateApp(app)
    guard let mb = axAttr(appEl, kAXMenuBarAttribute) else {
        fail("no menu bar")
    }
    let barItems = axChildren(mb as! AXUIElement)
    guard let topMenu = barItems.first(where: { (axString($0, kAXTitleAttribute) ?? "").localizedCaseInsensitiveContains(menuTitle) }) else {
        fail("menu '\(menuTitle)' not found")
    }
    AXUIElementPerformAction(topMenu, kAXPressAction as CFString)
    usleep(120_000)
    guard let targetItem = flatten(topMenu, maxDepth: 5).first(where: {
        axString($0.el, kAXRoleAttribute) == "AXMenuItem" &&
        (axString($0.el, kAXTitleAttribute) ?? "").localizedCaseInsensitiveContains(itemTitle)
    })?.el else {
        fail("menu item '\(itemTitle)' not found in '\(menuTitle)'")
    }
    let err = AXUIElementPerformAction(targetItem, kAXPressAction as CFString)
    if err != .success {
        fail("menu press failed: \(err.rawValue)")
    }
    print("menu \(menuTitle) -> \(itemTitle)")

case "screenshot":
    guard args.count >= 2 else { fail("screenshot requires <out.png>") }
    let (app, _) = appElement()
    activateApp(app)
    usleep(120_000)
    captureWindow(pid: app.processIdentifier, outPath: args[1], includeAll: hasFlag("--include-sheets"))
    print("saved \(args[1])")

case "rss":
    let (app, _) = appElement()
    let pid = app.processIdentifier
    let mainOut = runShell("/bin/ps", ["-o", "rss=", "-p", "\(pid)"]).trimmingCharacters(in: .whitespacesAndNewlines)
    let mainKB = Int(mainOut) ?? 0
    print("main pid=\(pid) rss_kb=\(mainKB) (\(String(format: "%.1f", Double(mainKB)/1024.0)) MB)")
    print(String(format: "total_kb=%d total_mb=%.1f (main=%.1f MB)", mainKB, Double(mainKB)/1024.0, Double(mainKB)/1024.0))

default:
    fail("unknown command: \(cmd)")
}
