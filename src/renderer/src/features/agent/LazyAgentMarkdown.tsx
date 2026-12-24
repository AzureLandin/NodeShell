import styles from './agent.module.css'
import { bindStyles } from '../../ui/class-names'
import { memo, useEffect, useSyncExternalStore } from 'react'

const classes = bindStyles(styles)

type AgentMarkdownComponent = (typeof import('./AgentMarkdown'))['AgentMarkdown']

/**
 * react-markdown and remark-gfm dominate the agent bundle and are only needed
 * once an assistant reply exists. The first assistant entry starts the shared
 * load; until it resolves (or if the chunk fails) escaped plain text renders.
 */
let loadedAgentMarkdown: AgentMarkdownComponent | null = null
let agentMarkdownLoad: Promise<void> | null = null
const agentMarkdownListeners = new Set<() => void>()

function subscribeAgentMarkdown(listener: () => void): () => void {
  if (loadedAgentMarkdown) return () => {}
  agentMarkdownListeners.add(listener)
  return () => {
    agentMarkdownListeners.delete(listener)
  }
}

function getLoadedAgentMarkdown(): AgentMarkdownComponent | null {
  return loadedAgentMarkdown
}

function loadAgentMarkdown(): Promise<void> {
  if (loadedAgentMarkdown || agentMarkdownLoad) {
    return agentMarkdownLoad ?? Promise.resolve()
  }
  agentMarkdownLoad = import('./AgentMarkdown').then(
    (module) => {
      loadedAgentMarkdown = module.AgentMarkdown
      agentMarkdownLoad = null
      const listeners = [...agentMarkdownListeners]
      agentMarkdownListeners.clear()
      for (const listener of listeners) listener()
    },
    () => {
      // Clear the failed attempt so a remount or later reply can retry.
      agentMarkdownLoad = null
    }
  )
  return agentMarkdownLoad
}

/**
 * Memoized on text so unchanged completed replies skip the wrapper on every
 * streamed delta; the loaded markdown component keeps a stable identity.
 */
export const LazyAgentMarkdown = memo(function LazyAgentMarkdown({
  text
}: {
  text: string
}): React.JSX.Element {
  const Loaded = useSyncExternalStore(
    subscribeAgentMarkdown,
    getLoadedAgentMarkdown,
    getLoadedAgentMarkdown
  )

  useEffect(() => {
    if (Loaded) return
    void loadAgentMarkdown()
  }, [Loaded])

  if (!Loaded) {
    return (
      <div className={classes('agent-md')}>
        <p className={classes('agent-msg-text')}>{text}</p>
      </div>
    )
  }
  return <Loaded text={text} />
})
