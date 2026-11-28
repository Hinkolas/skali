import SwiftUI
import UIKit

extension View {
    /// Runs `action` once the navigation push that brought this view on
    /// screen has finished, or right away when it came without one (a
    /// tab's root, a page returned to).
    func onPushSettled(_ action: @escaping () -> Void) -> some View {
        background(PushSettledReader(action: action))
    }
}

private struct PushSettledReader: UIViewRepresentable {
    let action: () -> Void

    func makeUIView(context: Context) -> ReaderView {
        let view = ReaderView()
        view.action = action
        view.isUserInteractionEnabled = false
        return view
    }

    func updateUIView(_ view: ReaderView, context: Context) {
        view.action = action
    }

    final class ReaderView: UIView {
        var action: (() -> Void)?
        private var settled = false

        override func didMoveToWindow() {
            super.didMoveToWindow()
            guard window != nil, !settled else { return }
            settled = true
            if let coordinator = controller?.transitionCoordinator {
                coordinator.animate(alongsideTransition: nil) { [weak self] _ in self?.action?() }
            } else {
                DispatchQueue.main.async { [weak self] in self?.action?() }
            }
        }

        /// The view controller hosting this view.
        private var controller: UIViewController? {
            var responder: UIResponder? = next
            while let current = responder {
                if let controller = current as? UIViewController { return controller }
                responder = current.next
            }
            return nil
        }
    }
}
