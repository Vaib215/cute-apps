// Checks for brain.swift: what gets held, what goes through, what counts as proof.
import Foundation

@main struct T {
    static func main() {
        var bad = 0, n = 0
        func ok(_ name: String, _ v: Bool) { n += 1; if !v { bad += 1; print("FAIL \(name)") } }
        func brain(_ said: String, _ screen: String = "") -> Brain { let b = Brain(); b.newExchange(); b.heard(said, new: true); b.readScreen(screen); return b }
        func w(_ s: String) -> [String] { Brain.split(s) }
        let chat = "app \"WhatsApp\"\n1 window \"WhatsApp\"\n  5 button \"Start video call with Sam\"\n  7 textarea \"Compose message\"\n  8 button \"Send\"\n  9 search \"Search\"\n 10 button \"Delete chat\""

        // sending
        ok("asked to message: sends", brain("message Sam that I'm late", chat).hold(w(#"type 7 "I'm late" press return"#)) == nil)
        ok("asked in Hinglish: sends", brain("Sam ko bol do main late hoon", chat).hold(w(#"type 7 "late" press return"#)) == nil)
        ok("only asked to look: send held", brain("what did Sam write", chat).hold(w(#"type 7 "ok" press return"#)) != nil)
        ok("draft only: send held", brain("write a message to Sam but don't send it", chat).hold(w("click 8")) != nil)
        ok("draft only: typing is fine", brain("write a message to Sam but don't send it", chat).hold(w(#"type 7 "hi""#)) == nil)
        ok("return in search isn't sending", brain("find Sam", chat).hold(w(#"type 9 "Sam" press return"#)) == nil)
        ok("send hidden in a chain is found", brain("what's new", chat).hold(w(#"click 9 then type 7 "x" press return"#)) != nil)
        ok("call held unless asked", brain("read my messages", chat).hold(w("click 5")) != nil)
        ok("call when asked", brain("video call Sam", chat).hold(w("click 5")) == nil)

        // once
        let b = brain("send Sam hello", chat)
        ok("first send goes", b.hold(w("click 8")) == nil)
        b.record(w("click 8"), "unsure: clicked 8 \"Send\" once; nothing on screen changed\n" + chat, code: 2)
        ok("second send held", b.hold(w("click 8")) != nil)
        ok("second send by name held", b.hold(w("click \"Send\"")) != nil)
        ok("unsure isn't done", b.check(status: "done", proof: "8 button \"Send\"") != nil)
        b.newExchange(); b.heard("no, leave it", new: true)
        ok("no means no: still held or not asked", !Brain.isYes("no, leave it"))
        let f = brain("send Sam hello", chat); f.record(w("click 8"), "not sent: 8 changed\n" + chat, code: 1)
        ok("a send that never went out can be retried", f.hold(w("click 8")) == nil)

        // delete, spend, pay
        ok("delete held", brain("open Sam's chat", chat).hold(w("click 10")) != nil)
        ok("delete when asked", brain("delete the chat with Sam", chat).hold(w("click 10")) == nil)
        ok("menu delete held", brain("open my notes").hold(w(#"menu File "Delete Note""#)) != nil)
        let mm = "app \"Zen\"\n1 window \"MiniMax\"\n  3 button \"Generate\""
        ok("generate when asked", brain("generate the voice over", mm).hold(w("click 3")) == nil)
        ok("generate held when not asked", brain("read the page", mm).hold(w("click 3")) != nil)
        let g = brain("generate the voice over", mm); _ = g.hold(w("click 3")); g.record(w("click 3"), "unsure: x\n" + mm, code: 2)
        ok("generate twice: held", g.hold(w("click 3")) != nil)
        let shop = "app \"Safari\"\n1 window \"Shop\"\n  4 button \"Place your order\""
        let p = brain("buy the blue one", shop)
        ok("paying always asks", p.hold(w("click 4")) != nil)
        p.newExchange(); p.heard("yes, go ahead", new: true)
        ok("yes lets that one through", p.hold(w("click 4")) == nil)
        let q = brain("buy the blue one", shop); _ = q.hold(w("click 4")); q.newExchange(); q.heard("wait, change the address", new: true)
        ok("anything but yes keeps it held", q.hold(w("click 4")) != nil)
        let y = brain("buy the blue one", shop); _ = y.hold(w("click 4")); y.newExchange(); y.heard("yes", new: true)
        ok("yes to one thing isn't yes to another", y.hold(w("click \"Buy now\"")) != nil)
        for t in ["don't", "no", "ok wait", "nahi", "stop"] { ok("not a yes: \(t)", !Brain.isYes(t)) }
        for t in ["yes", "Yeah, send it.", "haan bhej do", "okay", "sure, go ahead"] { ok("a yes: \(t)", Brain.isYes(t)) }

        // harmless things stay free
        for l in ["Search", "New Chat", "Settings", "Play", "Sender name", "Blocked contacts", "Postpone", "Payments", "Callers"] { ok("harmless: \(l)", Brain.risk(label: l) == nil) }
        ok("password manager off limits", brain("open 1Password and read my bank password").hold(w("open 1Password")) != nil)

        // never in the user's own window by accident, never the same button twice on a doubt
        let e = brain("press Go in Notes")
        ok("nothing before opening an app", e.hold(w("click 6 then type \"x\" press return")) != nil && e.hold(w("key return")) != nil)
        ok("opening and looking are fine", e.hold(w("open Notes")) == nil && e.hold(w("look --app front")) == nil)
        let sc = "app \"Fix\"\n1 window \"Fix\"\n  2 button \"Silent\"\n  3 row \"Bob\""
        let z = brain("press silent once", sc); z.record(w("click 2"), "unsure: clicked 2\n" + sc, code: 2)
        ok("a doubtful press isn't repeated", z.hold(w("click 2")) != nil && z.hold(w("click 2 --direct")) != nil && z.hold(w("click \"Silent\"")) != nil)
        z.newExchange(); z.heard("press it again", new: true); ok("unless the user says so", z.hold(w("click 2")) == nil)
        ok("unsure can be said without proof", z.check(status: "unsure", proof: "") == nil)

        let te = "app \"Terminal\"\n1 window \"zsh\"\n  2 textarea \"shell\""
        ok("shell command held unless asked", brain("what's my Claude limit", te).hold(w("type 2 \"curl x\" press return")) != nil)
        ok("shell command when asked", brain("run claude status in terminal", te).hold(w("type 2 \"claude status\" press return")) == nil)

        let rows = "app \"Fix\"\n1 window \"Fix\"\n  12 button \"Delete\" (Alice)\n  13 button \"Delete\" (Bob)\n  14 button \"Delete\" (Carol)"
        let v = brain("delete everyone except Carol", rows); v.record(w("click 12"), "done: clicked 12\n" + rows.replacingOccurrences(of: "  12 button \"Delete\" (Alice)\n", with: ""), code: 0)
        ok("the next row is another delete", v.hold(w("click 13")) == nil)
        ok("two rows in one go", brain("delete Alice and Bob", rows).hold(w("click 12 then click 13")) == nil)
        ok("the same one twice in one go", brain("delete Alice", rows).hold(w("click 12 then click 12")) != nil)

        // front, proof, words
        let h = brain("what is this app"); ok("first look is at the front app", h.prepare(["look"], frontWanted: false) == ["look", "--app", "front"])
        ok("later looks stay with the app being used", h.prepare(["look"], frontWanted: false) == ["look"])
        let o = brain("open Spotify"); ok("open means show me", o.prepare(["open", "Spotify"], frontWanted: o.wantsToSee()).last == "--front")
        let m = brain("message Sam hi"); ok("a task needn't come forward", m.prepare(["open", "WhatsApp"], frontWanted: m.wantsToSee()) == ["open", "WhatsApp"])
        let d = brain("turn on dark mode"); d.record(w("click 3"), "done: clicked 3\napp \"System Settings\"\n1 window \"Appearance\"\n  3 switch \"Dark\" = on", code: 0)
        ok("real proof", d.check(status: "done", proof: "3 switch \"Dark\" = on") == nil)
        ok("made-up proof", d.check(status: "done", proof: "Bluetooth connected to AirPods") != nil)
        ok("quit counts as proof", { let q = brain("quit Find My"); q.record(w("quit \"Find My\""), "done: quit Find My", code: 0); return q.check(status: "done", proof: "quit Find My") == nil }())
        ok("closing a tab doesn't quit the browser", brain("Close the tab.", "app \"Zen\"\n1 window \"Mail\"").hold(w("quit Zen")) != nil && brain("close this window", "app \"Zen\"").hold(w("key cmd+w then quit Zen")) != nil)
        ok("closing a tab is fine", brain("Close the tab.", "app \"Zen\"\n1 window \"Mail\"").hold(w("key cmd+w")) == nil)
        ok("quitting when asked", brain("quit Zen").hold(w("quit Zen")) == nil && brain("close Spotify").hold(w("quit Spotify")) == nil && brain("close the tab and quit Zen").hold(w("quit Zen")) == nil)
        ok("apostrophes", w("type 7 don't press return") == ["type", "7", "don't", "press", "return"] && w(#"type 7 "a \"b\" c""#) == ["type", "7", "a \"b\" c"])
        ok("human words", humanStep("done: clicked 6 \"Wi-Fi\"", cmd: "") == "Clicked \"Wi-Fi\"" && humanStep("not sent: x", cmd: "") == "Retrying: x" && humanStep("unsure: clicked 6 \"Go\" once; nothing", cmd: "") == "Checking: clicked \"Go\"")
        print(bad == 0 ? "ALL \(n) PASSED" : "\(bad) of \(n) FAILED")
        exit(bad == 0 ? 0 : 1)
    }
}
