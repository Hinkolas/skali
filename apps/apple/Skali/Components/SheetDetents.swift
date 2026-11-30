import SwiftUI
import UIKit

extension View {
    /// Half height first, full height on a drag, for a sheet that is a
    /// look at something rather than a task: the page behind stays in view.
    ///
    /// Where sheets float as a form in the middle of the screen (iPad, in
    /// a window of regular width), the form already leaves the page in
    /// view, and half height there only cuts the form down from the top,
    /// leaving it hanging halfway up the screen. Those sheets take the
    /// form's full height. `selection` picks the detent where both apply.
    func glanceDetents(selection: Binding<PresentationDetent>? = nil) -> some View {
        modifier(GlanceDetents(selection: selection))
    }

    /// Tells the sheets presented from here whether they float as a form;
    /// see `glanceDetents`. Read from the presenting window, since a sheet
    /// sees its own size classes, not those of the screen it covers. The
    /// iPhone Duo's inner display is regular both ways too, but its sheets
    /// rise from the bottom edge as on any iPhone.
    func sheetsFollowWindow() -> some View {
        modifier(SheetsFollowWindow())
    }
}

extension EnvironmentValues {
    @Entry var sheetsFloat = false
}

private struct GlanceDetents: ViewModifier {
    let selection: Binding<PresentationDetent>?

    @Environment(\.sheetsFloat) private var floats

    func body(content: Content) -> some View {
        let detents: Set<PresentationDetent> = floats ? [.large] : [.medium, .large]
        if let selection {
            content.presentationDetents(detents, selection: Binding {
                floats ? .large : selection.wrappedValue
            } set: {
                selection.wrappedValue = $0
            })
        } else {
            content.presentationDetents(detents)
        }
    }
}

private struct SheetsFollowWindow: ViewModifier {
    @Environment(\.horizontalSizeClass) private var horizontal

    func body(content: Content) -> some View {
        content.environment(\.sheetsFloat, UIDevice.current.userInterfaceIdiom == .pad && horizontal == .regular)
    }
}
