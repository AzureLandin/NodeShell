import { Dialog as BaseDialog } from '@base-ui/react/dialog'
import './dialog.css'

// Derive compatibility types from the installed library. Application close
// policy belongs to ModalShell; vendor event unions are not copied here.
type DialogRootProps = BaseDialog.Root.Props
type DialogPopupProps = BaseDialog.Popup.Props
export type DialogChangeDetails = Parameters<NonNullable<DialogRootProps['onOpenChange']>>[1]
export type DialogPartState = Pick<BaseDialog.Popup.State, 'open' | 'transitionStatus'>
export type DialogClassName = string | ((state: DialogPartState) => string | undefined) | undefined

export function DialogRoot(props: DialogRootProps): React.JSX.Element {
  return <BaseDialog.Root {...props} />
}

type DialogPortalProps = BaseDialog.Portal.Props

export function DialogPortal(props: DialogPortalProps): React.JSX.Element {
  return <BaseDialog.Portal {...props} />
}

type DialogBackdropProps = BaseDialog.Backdrop.Props

export function DialogBackdrop(props: DialogBackdropProps): React.JSX.Element {
  return <BaseDialog.Backdrop {...props} />
}

type DialogViewportProps = BaseDialog.Viewport.Props

export function DialogViewport(props: DialogViewportProps): React.JSX.Element {
  return <BaseDialog.Viewport {...props} />
}

export function DialogPopup(props: DialogPopupProps): React.JSX.Element {
  return <BaseDialog.Popup {...props} />
}

type DialogTitleProps = BaseDialog.Title.Props

export function DialogTitle(props: DialogTitleProps): React.JSX.Element {
  return <BaseDialog.Title {...props} render={<h3 />} />
}
