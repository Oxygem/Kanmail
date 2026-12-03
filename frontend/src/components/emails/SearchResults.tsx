import _ from "lodash";
import React from "react";

import { subscribe } from "../../stores/base.tsx";
import searchStore, { ISearchStoreProps } from "../../stores/search.ts";
import {
  formatEmpty,
  formatGroupCount,
  formatOtherFolders,
  formatResultCount,
  getHighlightPattern,
  getResultsRows,
  getTabs,
  splitFailures,
  TAB_ALL,
  TAB_BOARD,
} from "../../util/search.ts";
import SearchResultGroup, { keepFocus, SearchFailures, SearchResultRows } from "./SearchResultGroup.tsx";

@subscribe(searchStore)
export default class SearchResults extends React.Component<ISearchStoreProps> {
  isPending() {
    return this.props.boardPending || this.props.otherPending;
  }

  getTotal() {
    return this.props.board.length + this.props.other.length;
  }

  renderHead() {
    const { board, other, resultsQuery, otherFolders } = this.props;
    const total = this.getTotal();

    if (total === 0) {
      return (
        <div className="results-head">
          <h3>{this.isPending() ? `Searching for “${resultsQuery}”…` : formatEmpty(resultsQuery)}</h3>
        </div>
      );
    }

    const summary = _.compact([
      board.length > 0 && `${board.length.toLocaleString()} on your board`,
      other.length > 0 && `${other.length.toLocaleString()} in ${formatOtherFolders(otherFolders)}`,
      this.isPending() && "Searching…",
    ]);

    return (
      <div className="results-head">
        <h3>
          {formatResultCount(total)} for “{resultsQuery}”
        </h3>
        <span className="summary">{summary.join(" · ")}</span>
      </div>
    );
  }

  renderTabs() {
    if (this.getTotal() === 0) {
      return null;
    }

    return (
      <div className="tabs" role="tablist">
        {_.map(getTabs(this.props, this.props.otherFolders), (tab) => (
          <button
            type="button"
            role="tab"
            key={tab.id}
            aria-selected={tab.id === this.props.tab}
            className={`btn-tab ${tab.id === this.props.tab ? "active" : ""}`}
            onMouseDown={keepFocus}
            onClick={() => searchStore.setTab(tab.id)}
          >
            {tab.label} <b>{tab.count.toLocaleString()}</b>
          </button>
        ))}
      </div>
    );
  }

  renderList() {
    const { board, other, tab, showOlder, resultsQuery, threadOpen } = this.props;
    const rows = getResultsRows(this.props, tab, showOlder);
    const failures = splitFailures(this.props.failures);
    const shared = {
      pattern: getHighlightPattern(resultsQuery),
      selectedRow: searchStore.getSelectedRow(),
      threadOpen,
    };

    if (tab !== TAB_ALL) {
      return (
        <>
          <SearchResultRows {...shared} rows={tab === TAB_BOARD ? rows.board : rows.other} />
          <SearchFailures failures={tab === TAB_BOARD ? failures.board : failures.other} />
        </>
      );
    }

    const olderCount = other.length - rows.other.length;

    return (
      <>
        <SearchResultGroup
          {...shared}
          title="On your board"
          rows={rows.board}
          count={formatGroupCount(rows.board.length, board.length)}
          pending={this.props.boardPending}
          failures={failures.board}
        />
        <SearchResultGroup
          {...shared}
          title={formatOtherFolders(this.props.otherFolders)}
          rows={rows.other}
          count={`${other.length}`}
          pending={this.props.otherPending}
          failures={failures.other}
        />
        {olderCount > 0 && (
          <div className="show-older">
            <button type="button" className="btn-older" onMouseDown={keepFocus} onClick={searchStore.showOlder}>
              Show {olderCount.toLocaleString()} older {olderCount === 1 ? "result" : "results"}
            </button>
          </div>
        )}
      </>
    );
  }

  render() {
    if (this.props.surface !== "results") {
      return null;
    }

    return (
      <div className={`km-results ${this.props.threadOpen ? "beside-thread" : ""}`}>
        {this.renderHead()}
        {this.renderTabs()}
        <div className="results-list" role="listbox" aria-label="Search results">
          {this.renderList()}
        </div>
      </div>
    );
  }
}
