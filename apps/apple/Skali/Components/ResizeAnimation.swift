import SwiftUI

/// Content that eases into a new width instead of taking it in one step:
/// showing or hiding the iPad sidebar resizes the content without
/// animating it. The width is read in the same pass as the new size, so
/// the change the animation applies to is that resize itself.
///
/// The animation does not cross into pages a navigation stack pushes,
/// which are hosted on their own: each tab's root and each pushed page
/// takes it (`animatesResize()`). Sheets keep their size and do without.
struct ResizeAnimating<Content: View>: View {
    @ViewBuilder let content: Content

    var body: some View {
        GeometryReader { proxy in
            content
                .animation(.smooth(duration: 0.35), value: proxy.size.width)
        }
    }
}

extension View {
    /// Eases this page into a new width; see `ResizeAnimating`.
    func animatesResize() -> some View {
        ResizeAnimating { self }
    }
}
