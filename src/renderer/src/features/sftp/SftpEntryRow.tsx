import styles from './sftp.module.css'
import { bindStyles } from '../../ui/class-names'
import { FontAwesomeIcon } from '@fortawesome/react-fontawesome'
import { faFile, faFolder } from '@fortawesome/free-solid-svg-icons'
import { formatSize, formatTime, type SftpEntry } from './sftp-format'

const classes = bindStyles(styles)

interface SftpEntryRowProps {
  entry: SftpEntry
  selected: boolean
  onSelect: (path: string) => void
  onActivate: (entry: SftpEntry) => void
  onContextMenu: (entry: SftpEntry, event: React.MouseEvent) => void
}

/** One file/folder row of the SFTP browser; selection and actions stay owned by the panel. */
export function SftpEntryRow({
  entry,
  selected,
  onSelect,
  onActivate,
  onContextMenu
}: SftpEntryRowProps): React.JSX.Element {
  return (
    <li
      className={classes(
        `sftp-item${entry.isDirectory ? ' sftp-item-dir' : ''}${selected ? ' sftp-item-selected' : ''}`
      )}
      onContextMenu={(e) => onContextMenu(entry, e)}
    >
      <button
        type="button"
        className={classes('sftp-item-main')}
        onClick={() => onSelect(entry.path)}
        onDoubleClick={() => onActivate(entry)}
        onContextMenu={(e) => onContextMenu(entry, e)}
      >
        <span className={classes('sftp-col-name')} title={entry.name}>
          <FontAwesomeIcon
            icon={entry.isDirectory ? faFolder : faFile}
            className={classes(
              `sftp-item-icon${entry.isDirectory ? ' sftp-item-icon-dir' : ' sftp-item-icon-file'}`
            )}
            aria-hidden
          />
          {entry.name}
        </span>
        <span className={classes('sftp-col-size')}>
          {entry.isDirectory ? '—' : formatSize(entry.size)}
        </span>
        <span className={classes('sftp-col-mtime')}>{formatTime(entry.modifyTime)}</span>
      </button>
    </li>
  )
}
