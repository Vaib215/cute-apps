// The drawing board without the illustrator: reading its answer, and keeping everything but drawing off the page.
import AppKit
import WebKit

@main struct DrawTest {
    static func main() {
        var n = 0, bad = 0
        func ok(_ name: String, _ v: Bool) { n += 1; if !v { bad += 1; print("FAIL \(name)") } }

        let answer = "TITLE: Leaf\nSTEP: A leaf.\n<path d=\"M0 0L9 9\"/>\n<g class=\"pen\">\n  <path d=\"M1 1\"/>\n  <text x=\"1\" y=\"2\">a < b</text>\n</g>\nSTEP: Light.\n```\n<image data-find=\"Sun\" x=\"1\"/>\n<circle r=\"4\"/>"
        let want: [DrawingReader.Piece] = [.title("Leaf"), .step("A leaf."), .art("<path d=\"M0 0L9 9\"/>\n"),
            .art("<g class=\"pen\">\n<path d=\"M1 1\"/>\n<text x=\"1\" y=\"2\">a < b</text>\n</g>\n"), .step("Light."), .art("<image data-find=\"Sun\" x=\"1\"/>\n"), .art("<circle r=\"4\"/>\n")]
        for size in [1, 3, 7, 1000] {   // it comes in pieces of any size
            var r = DrawingReader(), got: [DrawingReader.Piece] = [], rest = Substring(answer)
            while !rest.isEmpty { got += r.read(String(rest.prefix(size))); rest = rest.dropFirst(size) }
            got += r.end()
            ok("read in pieces of \(size)", got == want)
        }
        ok("an unfinished element still comes out", { var r = DrawingReader(); _ = r.read("STEP: x\n<g>\n<path/>\n"); return r.end() == [.art("<g>\n<path/>\n")] }())
        ok("pictures wanted", Board.wanted("<image data-find=\"Blue whale\"/><image data-app=\"Safari\"/><rect data-find=\"\"/>").map { $0.0 + $0.1 } == ["findBlue whale", "appSafari"])

        let app = NSApplication.shared
        app.setActivationPolicy(.prohibited)
        let c = WKWebViewConfiguration(); c.defaultWebpagePreferences.allowsContentJavaScript = false
        let web = WKWebView(frame: NSRect(x: 0, y: 0, width: 400, height: 300), configuration: c)
        web.loadHTMLString(Board.page, baseURL: nil)
        let nasty = ["<script>window.x=1</script>", "<circle r='9' onload='window.x=1' onclick='x()'/>", "<image href='https://example.com/a.png' width='9'/>", "<foreignObject><img src='https://example.com/b'/></foreignObject>",
                     "<rect fill=\"url(https://example.com/c)\" style='background:url(https://example.com/d)' width='9' height='9'/>", "<a href='https://example.com'><path d='M0 0L50 50' stroke='red'/></a>",
                     "<style>*{fill:red}</style>", "<animate attributeName='href' values='https://example.com/e'/>", "</svg><img src=x onerror='window.x=1'>", "<path fill='url(#g)' d='M0 0L9 9'/>"]
        DispatchQueue.main.asyncAfter(deadline: .now() + 1.5) {
            let list = String(decoding: try! JSONSerialization.data(withJSONObject: nasty), as: UTF8.self)
            web.evaluateJavaScript(Board.script + ";begin(1600,900,false,true);\(list).forEach(add);[document.documentElement.outerHTML.includes('example.com'),!!document.querySelector('script,foreignObject,img,a,#art style'),/ on\\w+=/.test(art.outerHTML),window.x===undefined,art.outerHTML.includes('url(#g)'),art.querySelectorAll('circle').length].join()") { r, e in
                ok("only drawing gets on the page (\(r ?? e as Any))", r as? String == "false,false,false,true,true,1")
                print(bad == 0 ? "ALL \(n) PASSED" : "\(bad) of \(n) FAILED")
                exit(bad == 0 ? 0 : 1)
            }
        }
        app.run()
    }
}
