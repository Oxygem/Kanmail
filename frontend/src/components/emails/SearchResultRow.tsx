import _ from "lodash";
import React from "react";

import keyboard, { ThreadComponent } from "../../keyboard.ts";
import commandStore from "../../stores/command.ts";
import { Thread } from "../../stores/emails/base.ts";
import searchStore from "../../stores/search.ts";
import settingsStore from "../../stores/settings.ts";
import threadStore from "../../stores/thread.ts";
import { buildMovePage } from "../../util/commands.tsx";
import { scrollIntoList } from "../../util/element.ts";
import {
  decodeExcerpt,
  formatFolderName,
  formatWho,
  getPreview,
  ISearchRow,
} from "../../util/search.ts";
import { openReplyWindow } from "../../util/send.ts";
import { formatDate } from "../../util/string.ts";

interface ISearchResultRowProps {
  row: ISearchRow;
  thread: Thread;
  columnId: string;
  pattern: RegExp | null;
  selected: boolean;
  // Showing in the reader, which acts on whichever thread the keyboard holds
  open: boolean;
  selectOnHover: boolean;

  // Acting on a result leaves it where it is, so there's no neighbour for the
  // reader to move on to as there is on the board
  getPreviousThread: () => undefined;
  getNextThread: () => undefined;
  getPreviousColumn: () => undefined;
  getNextColumn: () => undefined;
}

function highlight(text: string, pattern: RegExp | null): React.ReactNode {
  if (!pattern) {
    return text;
  }
  return _.map(text.split(pattern), (part, i) => (i % 2 === 1 ? <mark key={i}>{part}</mark> : part));
}

function getMessageIds(thread: Thread): string[] {
  return _.map(thread, (message) => message.accountMessageId);
}

export default class SearchResultRow
  extends React.Component<ISearchResultRowProps>
  implements ThreadComponent {
  static defaultProps = {
    selectOnHover: false,
    getPreviousThread: _.noop,
    getNextThread: _.noop,
    getPreviousColumn: _.noop,
    getNextColumn: _.noop,
  };

  element: HTMLDivElement | null = null;
  private movedFrom: string[] = [];

  componentDidMount() {
    this.holdKeyboardWhileOpen();
  }

  componentDidUpdate(prevProps: ISearchResultRowProps) {
    this.holdKeyboardWhileOpen();

    if (this.props.selected && !prevProps.selected && this.element) {
      scrollIntoList(this.element);
    }

    const hasOtherMessages = !_.isEqual(getMessageIds(prevProps.thread), getMessageIds(this.props.thread));
    if (this.props.open && prevProps.open && hasOtherMessages) {
      searchStore.reloadThread(this.props.row);
    }
  }

  componentWillUnmount() {
    if (keyboard.currentComponent === this) {
      keyboard.setThreadComponent(null);
    }
  }

  holdKeyboardWhileOpen() {
    if (this.props.open) {
      keyboard.setThreadComponent(this);
    } else if (keyboard.currentComponent === this) {
      keyboard.setThreadComponent(null);
    }
  }

  setHover = _.noop;
  isWelcome = () => false;
  isBusy = () => this.props.row.busy;
  isStarred = () => this.props.thread.starred;
  isDeleteOnTrash = () => searchStore.isDeleteOnTrash(this.props.row);

  setIsMoving = (targetFolder: string) => {
    this.movedFrom = [this.props.columnId];
    searchStore.setMoving(this.props.row, targetFolder);
  };

  undoSetIsMoving = () => searchStore.undoMoving(this.props.thread, this.movedFrom);
  setMoveSent = () => searchStore.setMoveSent(this.props.thread);
  setMoved = () => searchStore.setMoved(this.props.thread);

  handleClick = () => {
    if (this.props.open) {
      threadStore.close();
    } else {
      searchStore.openThread(this.props.row);
    }
  };

  handleMouseMove = (ev: React.MouseEvent) => {
    if (this.props.selectOnHover && !keyboard.isCursorStationary(ev.clientX, ev.clientY)) {
      searchStore.select(this.props.row.id);
    }
  };

  handleClickMove = () => {
    if (!this.props.row.busy) {
      commandStore.open(buildMovePage(this));
    }
  };

  handleClickStar = () => searchStore.toggleStar(this.props.row);
  handleClickArchive = () => searchStore.archive(this.props.row);
  handleClickTrash = () => searchStore.trash(this.props.row);
  handleClickReply = () => openReplyWindow(this.props.thread[0], "reply");
  handleClickReplyAll = () => openReplyWindow(this.props.thread[0], "reply-all");
  handleClickForward = () => openReplyWindow(this.props.thread[0], "forward");

  renderIndicators() {
    const { thread } = this.props;
    const attachmentCount = _.sumBy(
      thread,
      (message) => _.filter(message.parts, (part) => part.description != "").length,
    );

    return (
      <span className="indicators">
        {thread.starred && <i className="fa fa-star" />}
        {thread.length > 1 && (
          <span>
            <i className="fa fa-envelope-o" /> {thread.length}
          </span>
        )}
        {attachmentCount > 0 && (
          <span>
            <i className="fa fa-paperclip" /> {attachmentCount}
          </span>
        )}
      </span>
    );
  }

  render() {
    const { row, thread, pattern } = this.props;
    const latestEmail = thread[0];

    const subject = thread.mergedThreads
      ? _.uniq(_.map(thread, (message) => message.subject)).join(", ")
      : latestEmail.subject;
    const preview = getPreview(decodeExcerpt(latestEmail.excerpt), subject, pattern);

    const classNames = ["km-result"];
    _.each(["selected", "open"], (key) => {
      if (this.props[key]) {
        classNames.push(key);
      }
    });
    if (thread.unread) {
      classNames.push("unread");
    }
    if (thread.deleted) {
      classNames.push("deleted");
    }
    if (row.inTransit) {
      classNames.push("in-transit");
    }

    return (
      <div
        className={classNames.join(" ")}
        role="option"
        aria-selected={this.props.selected}
        onClick={this.handleClick}
        onMouseMove={this.handleMouseMove}
        ref={(ref) => (this.element = ref)}
      >
        <div className="who">
          <span className="name">{formatWho(thread, row.folderName)}</span>
          <span className="acct">
            <span
              className="dot"
              style={{ background: settingsStore.getAccountAccentColor(latestEmail.accountID) || "var(--faint)" }}
            />
            <span className="acct-name">{settingsStore.getAccountName(latestEmail.accountID)}</span>
          </span>
        </div>
        <div className="what">
          <span className="subject">
            <span className="text">{highlight(subject, pattern)}</span>
            {this.renderIndicators()}
          </span>
          <span className="preview">{highlight(preview, pattern)}</span>
        </div>
        <span className={`tag ${row.inColumn ? "column" : "folder"}`}>
          {formatFolderName(row.folderName)}
        </span>
        <span className="when">{formatDate(latestEmail.date)}</span>
      </div>
    );
  }
}
