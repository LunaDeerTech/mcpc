// Luna's private native helper. JSON is read once from stdin and one JSON result
// or a raw PNG is written to stdout. Do not log screenshot contents or typed text.
import Foundation
import CoreGraphics
import ApplicationServices
import Carbon
import ScreenCaptureKit
import ImageIO
import UniformTypeIdentifiers
import Darwin

struct DesktopError: Error, CustomStringConvertible {
    let description: String
    init(_ description: String) { self.description = description }
}
struct Action: Decodable {
    let action: String
    let x: Int?, y: Int?, to_x: Int?, to_y: Int?
    let button: String?
    let delta_x: Int?, delta_y: Int?
    let keys: [String]?
    let text: String?
}
struct Request: Decodable { let operation: String; let action: Action? }
struct Status: Encodable {
    let platform = "darwin", backend = "CoreGraphics/ScreenCaptureKit"
    let capture_available: Bool, input_available: Bool
    let width: Int, height: Int
    let reason: String?
}
struct Response: Encodable {
    var status: Status? = nil
    var error: String? = nil
}

final class Cancellation: @unchecked Sendable {
    private let lock = NSLock()
    private var value = false
    func cancel() { lock.lock(); value = true; lock.unlock() }
    func check() throws {
        lock.lock(); let canceled = value; lock.unlock()
        if canceled { throw DesktopError("Desktop operation canceled") }
    }
}
let cancellation = Cancellation()
// Process cancellation must run while the worker is sending input. It only sets
// a flag; all input ownership and release stay on that worker via defer.
signal(SIGTERM, SIG_IGN)
signal(SIGINT, SIG_IGN)
let signals = [SIGTERM, SIGINT].map { number -> DispatchSourceSignal in
    let source = DispatchSource.makeSignalSource(signal: number, queue: .global())
    source.setEventHandler { cancellation.cancel() }
    source.resume()
    return source
}

func desktopStatus() -> Status {
    let display = CGMainDisplayID()
    let mode = CGDisplayCopyDisplayMode(display)
    let width = mode?.pixelWidth ?? CGDisplayPixelsWide(display)
    let height = mode?.pixelHeight ?? CGDisplayPixelsHigh(display)
    let session = CGSessionCopyCurrentDictionary() as? [String: Any]
    let onConsole = session?[kCGSessionOnConsoleKey as String] as? Bool ?? false
    let locked = session?["CGSSessionScreenIsLocked"] as? Bool ?? false
    let active = onConsole && !locked && width > 0 && height > 0 && CGDisplayIsActive(display) != 0
    let capture = active && CGPreflightScreenCaptureAccess()
    let input = active && AXIsProcessTrusted()
    var reasons: [String] = []
    if !active { reasons.append("No active, unlocked macOS console desktop. Run Luna in the logged-in user's session.") }
    let helperPath = CommandLine.arguments[0]
    if active && !capture { reasons.append("Grant Screen Recording permission to Luna or its native helper in System Settings > Privacy & Security, then restart Luna. Helper: \(helperPath)") }
    if active && !input { reasons.append("Grant Accessibility permission to Luna or its native helper in System Settings > Privacy & Security. Helper: \(helperPath)") }
    return Status(capture_available: capture, input_available: input, width: width, height: height, reason: reasons.isEmpty ? nil : reasons.joined(separator: " "))
}

func screenshot() async throws -> Data {
    let status = desktopStatus()
    guard status.capture_available else { throw DesktopError(status.reason ?? "Screen capture is unavailable") }
    try cancellation.check()
    let display = CGMainDisplayID()
    let image: CGImage
    if #available(macOS 14.0, *) {
        let content = try await SCShareableContent.excludingDesktopWindows(false, onScreenWindowsOnly: true)
        guard let screen = content.displays.first(where: { $0.displayID == display }) else {
            throw DesktopError("The primary display is unavailable to ScreenCaptureKit")
        }
        let filter = SCContentFilter(display: screen, excludingWindows: [])
        let config = SCStreamConfiguration()
        config.width = status.width
        config.height = status.height
        config.showsCursor = true
        image = try await SCScreenshotManager.captureImage(contentFilter: filter, configuration: config)
    } else {
        // The symbol remains the capture API on macOS 12–13. Resolve it at
        // runtime so current SDKs (which removed it) can still target macOS 12.
        typealias CaptureDisplay = @convention(c) (CGDirectDisplayID) -> Unmanaged<CGImage>?
        guard let library = dlopen("/System/Library/Frameworks/CoreGraphics.framework/CoreGraphics", RTLD_LAZY) else {
            throw DesktopError("Cannot load the macOS screen capture framework")
        }
        defer { dlclose(library) }
        guard let symbol = dlsym(library, "CGDisplayCreateImage"),
              let result = unsafeBitCast(symbol, to: CaptureDisplay.self)(display) else {
            throw DesktopError("macOS could not capture the primary display; check Screen Recording permission")
        }
        image = result.takeRetainedValue()
    }
    try cancellation.check()
    guard image.width == status.width && image.height == status.height else {
        throw DesktopError("Display resolution changed during capture; retry the screenshot")
    }
    let data = NSMutableData()
    guard let destination = CGImageDestinationCreateWithData(data, UTType.png.identifier as CFString, 1, nil) else {
        throw DesktopError("Cannot create PNG encoder")
    }
    CGImageDestinationAddImage(destination, image, nil)
    guard CGImageDestinationFinalize(destination) else { throw DesktopError("Cannot encode screenshot") }
    guard data.length <= 64 << 20 else { throw DesktopError("Native screenshot exceeds the 64 MiB encoding limit") }
    return data as Data
}

let keyCodes: [String: CGKeyCode] = [
    "a":0, "s":1, "d":2, "f":3, "h":4, "g":5, "z":6, "x":7, "c":8, "v":9,
    "b":11, "q":12, "w":13, "e":14, "r":15, "y":16, "t":17,
    "1":18, "2":19, "3":20, "4":21, "6":22, "5":23, "9":25, "7":26, "8":28, "0":29,
    "o":31, "u":32, "i":34, "p":35, "l":37, "j":38, "k":40, "n":45, "m":46,
    "enter":36, "tab":48, "space":49, "backspace":51, "escape":53,
    "meta":55, "shift":56, "alt":58, "ctrl":59,
    "f1":122, "f2":120, "f3":99, "f4":118, "f5":96, "f6":97, "f7":98, "f8":100,
    "f9":101, "f10":109, "f11":103, "f12":111,
    "home":115, "pageup":116, "delete":117, "end":119, "pagedown":121,
    "left":123, "right":124, "down":125, "up":126
]
let modifierFlags: [String: CGEventFlags] = ["meta":.maskCommand, "shift":.maskShift, "alt":.maskAlternate, "ctrl":.maskControl]

// Resolve ASCII shortcut names through the active keyboard layout. Named keys
// use hardware-independent semantics, while letters/digits follow what the user
// sees on their keyboard (including Shift for digits on AZERTY layouts).
@MainActor func resolvedKey(_ name: String) throws -> (CGKeyCode, CGEventFlags) {
    guard let special = keyCodes[name] else { throw DesktopError("Unsupported key name: \(name)") }
    guard name.utf8.count == 1 else { return (special, []) }
    // Carbon input source APIs must be used on the main thread. A session
    // can lose its input source while the helper is running (e.g. logout).
    let sources: [Unmanaged<TISInputSource>?] = [TISCopyCurrentKeyboardLayoutInputSource(),
                                                 TISCopyCurrentASCIICapableKeyboardLayoutInputSource()]
    for inputSource in sources.compactMap({ $0?.takeRetainedValue() }) {
        guard let property = TISGetInputSourceProperty(inputSource, kTISPropertyUnicodeKeyLayoutData) else { continue }
        let data = unsafeBitCast(property, to: CFData.self)
        guard let bytes = CFDataGetBytePtr(data) else { continue }
        let layout = UnsafeRawPointer(bytes).assumingMemoryBound(to: UCKeyboardLayout.self)
        for shifted in [false, true] {
            for code in UInt16(0)..<UInt16(128) {
                var deadState: UInt32 = 0
                var length = 0
                var characters = [UniChar](repeating: 0, count: 4)
                let result = UCKeyTranslate(layout, code, UInt16(kUCKeyActionDown),
                    shifted ? UInt32(shiftKey >> 8) : 0, UInt32(LMGetKbdType()),
                    OptionBits(kUCKeyTranslateNoDeadKeysMask), &deadState, 4, &length, &characters)
                if result == noErr && length > 0 &&
                    String(decoding: characters.prefix(Int(length)), as: UTF16.self).lowercased() == name {
                    return (CGKeyCode(code), shifted ? .maskShift : [])
                }
            }
        }
    }
    throw DesktopError("The current keyboard layout cannot produce key \(name); use the type action for Unicode text")
}

func pause(_ seconds: TimeInterval) throws {
    try cancellation.check()
    Thread.sleep(forTimeInterval: seconds)
    try cancellation.check()
}
func point(_ x: Int?, _ y: Int?, _ status: Status) throws -> CGPoint {
    guard let x, let y, x >= 0, y >= 0, x < status.width, y < status.height else {
        throw DesktopError("Mouse coordinates are outside the primary display")
    }
    let bounds = CGDisplayBounds(CGMainDisplayID())
    return CGPoint(x: bounds.minX + CGFloat(x) * bounds.width / CGFloat(status.width),
                   y: bounds.minY + CGFloat(y) * bounds.height / CGFloat(status.height))
}

@MainActor func perform(_ action: Action) throws {
    let status = desktopStatus()
    guard status.input_available else { throw DesktopError(status.reason ?? "Desktop input is unavailable") }
    try cancellation.check()
    guard let source = CGEventSource(stateID: .hidSystemState) else { throw DesktopError("Cannot create macOS input source") }
    source.localEventsSuppressionInterval = 0
    var heldKeys: [(CGKeyCode, CGEventFlags)] = []
    var heldButton: (CGMouseButton, CGEventType)? = nil
    var lastPoint = CGPoint.zero
    // Send every owned release even when an intermediate event fails or the Go
    // process cancels this request. Do not release unrelated physical inputs.
    defer {
        for (key, flags) in heldKeys.reversed() {
            if let event = CGEvent(keyboardEventSource: source, virtualKey: key, keyDown: false) {
                event.flags = flags; event.post(tap: .cghidEventTap)
            }
        }
        if let (button, eventType) = heldButton {
            CGEvent(mouseEventSource: source, mouseType: eventType, mouseCursorPosition: lastPoint, mouseButton: button)?.post(tap: .cghidEventTap)
        }
    }
    func mouse(_ type: CGEventType, _ button: CGMouseButton, _ position: CGPoint, clicks: Int64 = 1) throws {
        try cancellation.check()
        guard let event = CGEvent(mouseEventSource: source, mouseType: type, mouseCursorPosition: position, mouseButton: button) else { throw DesktopError("Cannot create mouse event") }
        event.flags = []
        event.setIntegerValueField(.mouseEventClickState, value: clicks)
        lastPoint = position
        event.post(tap: .cghidEventTap)
    }
    func key(_ code: CGKeyCode, down: Bool, flags: CGEventFlags) throws {
        try cancellation.check()
        guard let event = CGEvent(keyboardEventSource: source, virtualKey: code, keyDown: down) else { throw DesktopError("Cannot create keyboard event") }
        event.flags = flags
        event.post(tap: .cghidEventTap)
    }
    let button: CGMouseButton
    let down: CGEventType, up: CGEventType, drag: CGEventType
    switch action.button ?? "left" {
    case "left", "": button = .left; down = .leftMouseDown; up = .leftMouseUp; drag = .leftMouseDragged
    case "right": button = .right; down = .rightMouseDown; up = .rightMouseUp; drag = .rightMouseDragged
    case "middle": button = .center; down = .otherMouseDown; up = .otherMouseUp; drag = .otherMouseDragged
    default: throw DesktopError("Unsupported mouse button")
    }
    switch action.action {
    case "move":
        try mouse(.mouseMoved, button, point(action.x, action.y, status))
    case "click", "double_click":
        let position = try point(action.x, action.y, status)
        try mouse(.mouseMoved, button, position)
        let clicks = action.action == "double_click" ? 2 : 1
        for click in 1...clicks {
            try mouse(down, button, position, clicks: Int64(click))
            heldButton = (button, up)
            try pause(0.025)
            try mouse(up, button, position, clicks: Int64(click))
            heldButton = nil
            if click < clicks { try pause(0.05) }
        }
    case "drag":
        let start = try point(action.x, action.y, status), end = try point(action.to_x, action.to_y, status)
        try mouse(.mouseMoved, button, start)
        try mouse(down, button, start)
        heldButton = (button, up)
        for step in 1...20 {
            try pause(0.01)
            let ratio = CGFloat(step) / 20
            try mouse(drag, button, CGPoint(x: start.x + (end.x-start.x)*ratio, y: start.y + (end.y-start.y)*ratio))
        }
        try mouse(up, button, end)
        heldButton = nil
    case "scroll":
        let position = try point(action.x, action.y, status)
        try mouse(.mouseMoved, button, position)
        let x = action.delta_x ?? 0, y = action.delta_y ?? 0
        guard x >= -100 && x <= 100 && y >= -100 && y <= 100 else { throw DesktopError("Scroll delta is too large") }
        guard let event = CGEvent(scrollWheelEvent2Source: source, units: .line, wheelCount: 2, wheel1: Int32(-y), wheel2: Int32(-x), wheel3: 0) else { throw DesktopError("Cannot create scroll event") }
        try cancellation.check()
        event.location = position
        event.flags = []
        event.post(tap: .cghidEventTap)
    case "key":
        guard let keys = action.keys, !keys.isEmpty, keys.count <= 8 else { throw DesktopError("Invalid key chord") }
        // Resolve the entire chord before posting its first key.
        let resolved = try keys.map { try resolvedKey($0) }
        var flags: CGEventFlags = []
        for (name, (code, requiredFlags)) in zip(keys, resolved) {
            let previous = flags
            flags.formUnion(requiredFlags)
            if let modifier = modifierFlags[name] { flags.formUnion(modifier) }
            try key(code, down: true, flags: flags)
            heldKeys.append((code, previous))
        }
        try pause(0.02)
        while let (code, previous) = heldKeys.last {
            try key(code, down: false, flags: previous)
            heldKeys.removeLast()
        }
    case "type":
        guard let text = action.text, text.utf8.count <= 16384 else { throw DesktopError("Text exceeds 16384 UTF-8 bytes") }
        // CGEvent Unicode strings bypass the active keyboard layout. Break only
        // at Unicode scalar boundaries so UTF-16 surrogate pairs stay together.
        var chunk: [UniChar] = []
        func sendChunk() throws {
            guard !chunk.isEmpty else { return }
            try cancellation.check()
            guard let press = CGEvent(keyboardEventSource: source, virtualKey: 0, keyDown: true),
                  let release = CGEvent(keyboardEventSource: source, virtualKey: 0, keyDown: false) else {
                throw DesktopError("Cannot create Unicode keyboard event")
            }
            press.flags = []; release.flags = []
            press.keyboardSetUnicodeString(stringLength: chunk.count, unicodeString: chunk)
            release.keyboardSetUnicodeString(stringLength: chunk.count, unicodeString: chunk)
            // No throwing/cancellation boundary between this matched pair.
            press.post(tap: .cghidEventTap); release.post(tap: .cghidEventTap)
            chunk.removeAll(keepingCapacity: true)
            try pause(0.002)
        }
        for scalar in text.unicodeScalars {
            let units = Array(String(scalar).utf16)
            if chunk.count + units.count > 20 { try sendChunk() }
            chunk.append(contentsOf: units)
        }
        try sendChunk()
    default: throw DesktopError("Unsupported computer action")
    }
}

func respond(_ response: Response) -> Never {
    do {
        let data = try JSONEncoder().encode(response)
        FileHandle.standardOutput.write(data)
        exit(0)
    } catch {
        FileHandle.standardError.write(Data("Could not encode helper response\n".utf8))
        exit(1)
    }
}

Task {
    do {
        var data = Data()
        while true {
            let chunk = FileHandle.standardInput.readData(ofLength: 8192)
            if chunk.isEmpty { break }
            guard data.count + chunk.count <= 131072 else { throw DesktopError("Computer helper request is too large") }
            data.append(chunk)
        }
        let request = try JSONDecoder().decode(Request.self, from: data)
        switch request.operation {
        case "status": respond(Response(status: desktopStatus()))
        case "screenshot":
            let png = try await screenshot()
            try cancellation.check()
            FileHandle.standardOutput.write(png)
            exit(0)
        case "action":
            guard let action = request.action else { throw DesktopError("Missing computer action") }
            try await MainActor.run { try perform(action) }
            respond(Response())
        default: throw DesktopError("Unknown computer helper operation")
        }
    } catch {
        respond(Response(error: String(describing: error)))
    }
}
// Keep the main OS thread pumping its run loop for Carbon keyboard services.
// The port keeps an otherwise idle command-line run loop alive until respond exits.
RunLoop.main.add(Port(), forMode: .default)
RunLoop.main.run()
