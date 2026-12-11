import AppKit

// Renders MCP Hub's DMG window background. Layout matches
// layout-settings.py: MCP Hub.app centered at (160, 190) and the
// Applications link at (440, 190), icons 110pt. Coordinates below are
// top-left based.
//
// The image is 480pt tall but everything that matters sits in the top ~360:
// recent Finder shows the tab, path and status bars according to the user's
// global preference, ignoring the DMG's own layout, and with all of them on
// only about the top 375pt of a 500pt window is visible.
func render(scale: CGFloat, to path: String) {
    let w: CGFloat = 600, h: CGFloat = 480
    let rep = NSBitmapImageRep(bitmapDataPlanes: nil, pixelsWide: Int(w * scale), pixelsHigh: Int(h * scale),
                               bitsPerSample: 8, samplesPerPixel: 4, hasAlpha: true, isPlanar: false,
                               colorSpaceName: .deviceRGB, bytesPerRow: 0, bitsPerPixel: 0)!
    rep.size = NSSize(width: w, height: h)
    NSGraphicsContext.saveGraphicsState()
    NSGraphicsContext.current = NSGraphicsContext(bitmapImageRep: rep)
    let ctx = NSGraphicsContext.current!.cgContext
    ctx.translateBy(x: 0, y: h); ctx.scaleBy(x: 1, y: -1)

    let p3 = { (r: CGFloat, g: CGFloat, b: CGFloat, a: CGFloat) in NSColor(displayP3Red: r, green: g, blue: b, alpha: a) }
    // A dark canvas in every appearance (Finder draws a DMG's background the
    // same in light and dark mode), tinted toward the icon's deep indigo
    // (P3 0.22/0.21/0.45). A lifted indigo marks the title and arrow; text
    // is light gray.
    let brand = p3(0.66, 0.66, 1.0, 1)
    let gray = NSColor(srgbRed: 0.70, green: 0.70, blue: 0.76, alpha: 1)
    NSGradient(starting: p3(0.13, 0.12, 0.22, 1), ending: p3(0.07, 0.07, 0.11, 1))!
        .draw(in: NSRect(x: 0, y: 0, width: w, height: h), angle: 90)

    // An indigo halo behind each icon spot.
    for cx in [160.0, 440.0] {
        let glow = NSGradient(colors: [p3(0.45, 0.43, 0.95, 0.32), p3(0.45, 0.43, 0.95, 0)])!
        glow.draw(fromCenter: NSPoint(x: cx, y: 190), radius: 0, toCenter: NSPoint(x: cx, y: 190), radius: 100, options: [])
    }

    // Finder draws icon labels in black over any background picture, dark
    // mode included, so a light pill under each label keeps it readable.
    for cx in [160.0, 440.0] {
        let pill = NSBezierPath(roundedRect: NSRect(x: cx - 58, y: 253, width: 116, height: 20), xRadius: 10, yRadius: 10)
        NSColor(srgbRed: 0.80, green: 0.80, blue: 0.84, alpha: 1).setFill()
        pill.fill()
    }

    let centered = NSMutableParagraphStyle(); centered.alignment = .center
    NSGraphicsContext.current = NSGraphicsContext(cgContext: ctx, flipped: true)
    ("Install MCP Hub" as NSString).draw(in: NSRect(x: 0, y: 34, width: w, height: 30), withAttributes: [
        .font: NSFont.systemFont(ofSize: 22, weight: .semibold), .foregroundColor: brand, .paragraphStyle: centered,
    ])
    ("Drag MCP Hub onto the Applications folder" as NSString).draw(in: NSRect(x: 0, y: 66, width: w, height: 20), withAttributes: [
        .font: NSFont.systemFont(ofSize: 13, weight: .regular), .foregroundColor: gray, .paragraphStyle: centered,
    ])

    // Arrow from the app toward Applications.
    brand.setStroke()
    let arrow = NSBezierPath()
    arrow.move(to: NSPoint(x: 242, y: 190)); arrow.line(to: NSPoint(x: 350, y: 190))
    arrow.lineWidth = 4; arrow.lineCapStyle = .round
    let dash: [CGFloat] = [0.1, 11]; arrow.setLineDash(dash, count: 2, phase: 0)
    arrow.stroke()
    let head = NSBezierPath()
    head.move(to: NSPoint(x: 346, y: 178)); head.line(to: NSPoint(x: 360, y: 190)); head.line(to: NSPoint(x: 346, y: 202))
    head.lineWidth = 4; head.lineCapStyle = .round; head.lineJoinStyle = .round
    head.stroke()

    ("austindrummond.com/apps/mcp-hub" as NSString).draw(in: NSRect(x: 0, y: 330, width: w, height: 18), withAttributes: [
        .font: NSFont.systemFont(ofSize: 11, weight: .medium), .foregroundColor: gray, .paragraphStyle: centered,
    ])
    NSGraphicsContext.restoreGraphicsState()
    try! rep.representation(using: .png, properties: [:])!.write(to: URL(fileURLWithPath: path))
}

let out = CommandLine.arguments[1]
render(scale: 1, to: out + "/background.png")
render(scale: 2, to: out + "/background@2x.png")
