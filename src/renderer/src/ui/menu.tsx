import type { ReactNode } from 'react'
import { Menu } from '@base-ui/react/menu'
import './ui.css'

/**
 * Thin wrappers around Base UI's menu primitives.
 *
 * The wrappers only carry the class names the app already uses, so `App.css`
 * keeps styling the surfaces untouched, plus a `data-bui-*` hook that the
 * scoped rules in `ui.css` target. Positioning, keyboard navigation,
 * dismissal, focus handling and close-on-select are Base UI's job.
 */

export interface MenuItemProps {
  /** Class name for the item. */
  className: string
  /** Disables the item. Base UI marks it with `aria-disabled`/`data-disabled`. */
  disabled?: boolean
  /** Invoked when the item is activated. Never called while disabled. */
  onClick?: () => void
  children: ReactNode
}

/**
 * A single menu entry.
 *
 * It keeps the native `<button>` element the app used before, so the existing
 * `App.css` rules keep applying. Base UI takes care of the roving focus, the
 * highlight state and of not firing `onClick` while the item is disabled.
 */
export function MenuItem({
  className,
  disabled = false,
  onClick,
  children
}: MenuItemProps): React.JSX.Element {
  return (
    <Menu.Item
      className={className}
      disabled={disabled}
      onClick={onClick}
      nativeButton
      render={<button type="button" />}
      data-bui-menu-item=""
    >
      {children}
    </Menu.Item>
  )
}

export interface MenuSeparatorProps {
  /** Class name for the separator. */
  className: string
}

/** Divider between groups of menu items. */
export function MenuSeparator({ className }: MenuSeparatorProps): React.JSX.Element {
  return <Menu.Separator className={className} data-bui-menu-separator="" />
}
