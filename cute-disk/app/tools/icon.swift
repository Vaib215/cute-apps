// Renders the app icon (a white drive with a heart on a soft squircle) to a 1024px PNG.
import AppKit
import SwiftUI

@main struct IconRenderer {
    @MainActor static func main() {
        let view = ZStack {
            RoundedRectangle(cornerRadius: 185, style: .continuous)
                .fill(LinearGradient(colors: [Color(red: 0.72, green: 0.9, blue: 1.0), Color(red: 0.84, green: 0.78, blue: 1.0)],
                                     startPoint: .topLeading, endPoint: .bottomTrailing))
                .frame(width: 824, height: 824)
            Image(systemName: "externaldrive.fill")
                .font(.system(size: 400, weight: .regular))
                .foregroundStyle(.white)
                .shadow(color: Color(red: 0.35, green: 0.35, blue: 0.6).opacity(0.25), radius: 18, y: 10)
                .offset(y: -10)
            Image(systemName: "heart.fill")
                .font(.system(size: 150, weight: .bold))
                .foregroundStyle(Color(red: 1.0, green: 0.55, blue: 0.68))
                .offset(x: 205, y: 190)
        }
        .frame(width: 1024, height: 1024)
        let r = ImageRenderer(content: view)
        r.scale = 1
        let rep = NSBitmapImageRep(cgImage: r.cgImage!)
        try! rep.representation(using: .png, properties: [:])!.write(to: URL(fileURLWithPath: CommandLine.arguments[1]))
    }
}
