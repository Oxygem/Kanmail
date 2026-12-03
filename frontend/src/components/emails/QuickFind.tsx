import _ from "lodash";
import React from "react";

import keyboard, { isMac } from "../../keyboard.ts";
import { subscribe } from "../../stores/base.tsx";
import searchStore, { ISearchStoreProps, SEE_ALL } from "../../stores/search.ts";
import {
  formatEmpty,
  formatGroupCount,
  formatOtherFolders,
  formatResultCount,
  getHighlightPattern,
  getQuickFindRows,
  splitFailures,
} from "../../util/search.ts";
import SearchResultGroup, { keepFocus } from "./SearchResultGroup.tsx";

@subscribe(searchStore)
export default class QuickFind extends React.Component<ISearchStoreProps> {
  renderGroups() {
    const { board, other, boardPending, otherPending, resultsQuery, threadOpen } = this.props;
    const rows = getQuickFindRows(this.props);
    const failures = splitFailures(this.props.failures);

    if (board.length + other.length === 0 && !boardPending && !otherPending && this.props.failures.length === 0) {
      return <p className="km-result-empty">{formatEmpty(resultsQuery)}</p>;
    }

    const shared = {
      pattern: getHighlightPattern(resultsQuery),
      selectedRow: searchStore.getSelectedRow(),
      threadOpen,
      selectOnHover: true,
    };

    return (
      <>
        <SearchResultGroup
          {...shared}
          title="On your board"
          rows={rows.board}
          count={formatGroupCount(rows.board.length, board.length)}
          pending={boardPending}
          failures={failures.board}
        />
        <SearchResultGroup
          {...shared}
          title={formatOtherFolders(this.props.otherFolders)}
          rows={rows.other}
          count={formatGroupCount(rows.other.length, other.length)}
          pending={otherPending}
          failures={failures.other}
        />
      </>
    );
  }

  handleSeeAllMouseMove = (ev: React.MouseEvent) => {
    if (!keyboard.isCursorStationary(ev.clientX, ev.clientY)) {
      searchStore.select(SEE_ALL);
    }
  };

  renderSeeAll() {
    const { board, other, boardPending, otherPending, selectedId } = this.props;
    const total = board.length + other.length;

    if (total === 0) {
      return null;
    }

    return (
      <button
        type="button"
        className={`btn-see-all ${selectedId === SEE_ALL ? "selected" : ""}`}
        onMouseMove={this.handleSeeAllMouseMove}
        onClick={searchStore.openResults}
      >
        {boardPending || otherPending ? "See all results" : `See all ${formatResultCount(total)}`}
        <i className="fa fa-arrow-right" />
      </button>
    );
  }

  render() {
    if (this.props.surface !== "quickFind") {
      return null;
    }

    return (
      <div
        className={`km-quick-find ${this.props.threadOpen ? "behind-thread" : ""}`}
        onMouseDown={keepFocus}
      >
        <div className="groups" role="listbox" aria-label="Quick find">
          {this.renderGroups()}
        </div>
        <div className="foot">
          <span className="hints">
            <span>↑ ↓ to move</span>
            <span>Enter to open</span>
            <span>{isMac ? "⌘" : "Ctrl"} Enter for all results</span>
            <span>Esc to close</span>
          </span>
          {this.renderSeeAll()}
        </div>
      </div>
    );
  }
}
