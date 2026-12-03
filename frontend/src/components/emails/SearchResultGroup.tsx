import _ from "lodash";
import React from "react";

import { ISearchFailure } from "../../stores/emails/search.ts";
import searchStore from "../../stores/search.ts";
import { formatFailures, ISearchRow } from "../../util/search.ts";
import SearchResultRow from "./SearchResultRow.tsx";

interface ISearchResultRowsProps {
  rows: ISearchRow[];
  pattern: RegExp | null;
  selectedRow: ISearchRow | undefined;
  threadOpen: boolean;
  selectOnHover?: boolean;
}

interface ISearchResultGroupProps extends ISearchResultRowsProps {
  title: string;
  count: string;
  pending: boolean;
  failures: ISearchFailure[];
}

// Keeps focus where it is, so the keys carry on working the results after a click
export const keepFocus = (ev: React.MouseEvent) => ev.preventDefault();

export function SearchResultRows({ rows, pattern, selectedRow, threadOpen, selectOnHover }: ISearchResultRowsProps) {
  return (
    <>
      {_.map(rows, (row) => (
        <SearchResultRow
          key={row.id}
          row={row}
          thread={row.thread}
          columnId={row.folderName}
          pattern={pattern}
          selected={row.id === selectedRow?.id}
          open={threadOpen && row.id === selectedRow?.id}
          selectOnHover={selectOnHover}
        />
      ))}
    </>
  );
}

export function SearchFailures({ failures }: { failures: ISearchFailure[] }) {
  if (failures.length === 0) {
    return null;
  }

  return (
    <p className="km-result-failure" role="alert">
      <i className="fa fa-exclamation-triangle" />
      <span>Couldn’t search {formatFailures(failures)}.</span>
      <button type="button" className="btn-retry" onMouseDown={keepFocus} onClick={searchStore.retry}>
        Retry
      </button>
    </p>
  );
}

export default function SearchResultGroup(props: ISearchResultGroupProps) {
  const { title, count, pending, failures, rows } = props;

  if (rows.length === 0 && !pending && failures.length === 0) {
    return null;
  }

  return (
    <div className="km-result-group" role="group" aria-label={title}>
      <h4 className="group-title">
        <span>{title}</span>
        {rows.length > 0 && <span>{count}</span>}
        {pending && <span className="pending">Searching…</span>}
      </h4>
      <SearchResultRows {...props} />
      <SearchFailures failures={failures} />
    </div>
  );
}
