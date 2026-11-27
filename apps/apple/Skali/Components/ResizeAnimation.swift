import SwiftUI
import UIKit

/// Content that eases into a new width instead of taking it in one step:
/// showing or hiding the iPad sidebar resizes the content without
/// animating it. The width is read in the same pass as the new size, so
/// the change the animation applies to is that resize itself.
///
/// A resize of the window itself is left alone. Unfolding the iPhone Duo
/// moves the app to the larger display, which should show the larger
/// layout as if it had been there all along, as folding it shows the
/// smaller one; rotating takes the system's own animation.
///
/// The animation does not cross into pages a navigation stack pushes,
/// which are hosted on their own: each tab's root and each pushed page
/// takes it (`animatesResize()`). Sheets keep their size and do without.
struct ResizeAnimating<Content: View>: View {
    @ViewBuilder let content: Content

    @State private var window = WindowResizes()

    var body: some View {
        GeometryReader { proxy in
            let eases = !window.resizedRecently()
            content
                .transaction(value: proxy.size.width) { transaction in
                    if eases { transaction.animation = .smooth(duration: 0.35) }
                }
                .environment(\.windowResizes, window)
        }
        .background(WindowReader(resizes: window))
    }
}

extension View {
    /// Eases this page into a new width; see `ResizeAnimating`.
    func animatesResize() -> some View {
        ResizeAnimating { self }
    }
}

/// Tells a resize of the window apart from a resize inside it. The window
/// is read from UIKit when asked, so the answer holds in the very layout
/// pass that carries the new size. The safe area settles over a few more
/// passes after the window changes, which count as part of that change.
@MainActor final class WindowResizes {
    fileprivate weak var window: UIWindow?
    private var size: CGSize?
    private var changedAt = Date.distantPast

    /// Whether the window changed size a moment ago, or is not known yet.
    func resizedRecently() -> Bool {
        guard let current = window?.bounds.size else { return true }
        if current != size {
            if size != nil { changedAt = .now }
            size = current
        }
        return Date.now.timeIntervalSince(changedAt) < 0.6
    }
}

extension EnvironmentValues {
    /// The window whose resizes the content takes without easing, from the
    /// nearest `ResizeAnimating`.
    @Entry var windowResizes: WindowResizes?
}

/// Hands the window it lands in to `WindowResizes`.
private struct WindowReader: UIViewRepresentable {
    let resizes: WindowResizes

    func makeUIView(context: Context) -> ReaderView {
        let view = ReaderView()
        view.resizes = resizes
        view.isUserInteractionEnabled = false
        return view
    }

    func updateUIView(_ view: ReaderView, context: Context) {}

    final class ReaderView: UIView {
        weak var resizes: WindowResizes?

        override func didMoveToWindow() {
            super.didMoveToWindow()
            resizes?.window = window
        }
    }
}
