import { Component, type ErrorInfo, type ReactNode } from 'react'
import i18n from '../i18n'

interface Props {
  children: ReactNode
  fallback?: ReactNode
}

interface State {
  error: Error | null
}

export class ErrorBoundary extends Component<Props, State> {
  state: State = { error: null }

  static getDerivedStateFromError(error: Error): State {
    return { error }
  }

  componentDidCatch(error: Error, info: ErrorInfo): void {
    console.error('UI crashed:', error, info.componentStack)
  }

  render(): ReactNode {
    if (this.state.error) {
      return (
        this.props.fallback ?? (
          <div className="error-boundary" role="alert">
            <p>
              {i18n.t('app.errorTitle')}: {this.state.error.message}
            </p>
            <button
              type="button"
              className="btn-secondary btn-sm"
              onClick={() => this.setState({ error: null })}
            >
              {i18n.t('app.retry')}
            </button>
          </div>
        )
      )
    }
    return this.props.children
  }
}
