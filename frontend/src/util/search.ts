import _ from "lodash";

import { ALIAS_FOLDERS } from "../constants.ts";
import { Thread } from "../stores/emails/base.ts";
import { ISearchFailure } from "../stores/emails/search.ts";
import settingsStore from "../stores/settings.ts";
import { capitalizeFirstLetter, formatAddress, joinNames } from "./string.ts";

export interface ISearchRow {
  id: string;
  thread: Thread;
  // The column or folder the thread is in, which is what its tag says
  folderName: string;
  inColumn: boolean;
  // The group it's listed in, which a move leaves alone until the next search
  onBoard: boolean;
  // Being moved or deleted, so not to be acted on again
  busy: boolean;
  // On its way, to be opened again once it's known where it landed
  inTransit: boolean;
}

export interface ISearchGroups {
  board: ISearchRow[];
  other: ISearchRow[];
  boardPending: boolean;
  otherPending: boolean;
}

export interface ISearchSelection extends ISearchGroups {
  selectedId: string | null;
}

export interface ISearchTab {
  id: string;
  label: string;
  count: number;
}

export const TAB_ALL = "all";
export const TAB_BOARD = "board";

const QUICK_FIND_BOARD_ROWS = 3;
const QUICK_FIND_OTHER_ROWS = 5;
const QUICK_FIND_LONE_GROUP_ROWS = 8;
const RESULTS_OTHER_ROWS = 7;
const PREVIEW_VISIBLE_CHARS = 60;
const PREVIEW_LEAD_CHARS = 30;
const SEARCH_OPERATORS = [
  "from", "to", "cc", "bcc", "is", "has", "before", "after",
  "older_than", "newer_than", "larger", "size", "smaller",
];

const getFolderTab = (folderName: string) => `folder:${folderName}`;

export function formatFolderName(folderName: string): string {
  return _.includes(ALIAS_FOLDERS, folderName) ? capitalizeFirstLetter(folderName) : folderName;
}

export function getRowId(thread: Thread): string {
  return thread[0].accountMessageId;
}

// The board shows a thread in one column only, with a workflow column taking
// it ahead of the inbox and the other standard folders
export function getThreadFolder(thread: Thread, columns: string[], otherFolders: string[]): string {
  const inColumns = _.filter(columns, (column) => _.includes(thread.allFolderNames, column));
  return (
    _.find(inColumns, (column) => !_.includes(ALIAS_FOLDERS, column))
    || inColumns[0]
    || _.find(otherFolders, (folderName) => _.includes(thread.allFolderNames, folderName))
    || thread.allFolderNames[0]
  );
}

export function hasMessage(row: ISearchRow, accountMessageId: string | null): boolean {
  return _.some(row.thread, (message) => message.accountMessageId === accountMessageId);
}

// A selected row that later results push past the cut keeps the last place
// before it, as what's selected is the email and not the position
function cutShort(rows: ISearchRow[], limit: number, selectedId: string | null): ISearchRow[] {
  const selectedRow = _.find(rows.slice(limit), (row) => hasMessage(row, selectedId));
  return selectedRow ? [...rows.slice(0, limit - 1), selectedRow] : rows.slice(0, limit);
}

export function getQuickFindRows({ board, other, boardPending, otherPending, selectedId }: ISearchSelection) {
  const boardIsOut = board.length === 0 && !boardPending;
  const otherIsOut = other.length === 0 && !otherPending;
  return {
    board: cutShort(board, otherIsOut ? QUICK_FIND_LONE_GROUP_ROWS : QUICK_FIND_BOARD_ROWS, selectedId),
    other: cutShort(other, boardIsOut ? QUICK_FIND_LONE_GROUP_ROWS : QUICK_FIND_OTHER_ROWS, selectedId),
  };
}

export function getResultsRows({ board, other, selectedId }: ISearchSelection, tab: string, showOlder: boolean) {
  if (tab === TAB_ALL) {
    return {
      board,
      other: showOlder ? other : cutShort(other, RESULTS_OTHER_ROWS, selectedId),
    };
  }
  if (tab === TAB_BOARD) {
    return { board, other: [] };
  }
  return {
    board: [],
    other: _.filter(other, (row) => getFolderTab(row.folderName) === tab),
  };
}

export function getTabs({ board, other }: ISearchGroups, otherFolders: string[]): ISearchTab[] {
  const tabs: ISearchTab[] = [
    { id: TAB_ALL, label: "All", count: board.length + other.length },
  ];
  if (board.length > 0) {
    tabs.push({ id: TAB_BOARD, label: "On your board", count: board.length });
  }

  const counts = _.countBy(other, (row) => row.folderName);
  const folderNames = _.sortBy(_.keys(counts), (folderName) => {
    const index = otherFolders.indexOf(folderName);
    return index < 0 ? otherFolders.length : index;
  });
  _.each(folderNames, (folderName) => {
    tabs.push({
      id: getFolderTab(folderName),
      label: formatFolderName(folderName),
      count: counts[folderName],
    });
  });

  return tabs;
}

export function formatOtherFolders(otherFolders: string[]): string {
  if (otherFolders.length === 0 || otherFolders.length > 3) {
    return "Other folders";
  }
  return joinNames(_.map(otherFolders, formatFolderName));
}

export function formatGroupCount(shown: number, total: number): string {
  return shown < total ? `${shown} of ${total}` : `${total}`;
}

export function formatResultCount(count: number): string {
  return `${count.toLocaleString()} ${count === 1 ? "result" : "results"}`;
}

export function formatEmpty(query: string): string {
  const { currentAccount } = settingsStore.props;
  const account = currentAccount ? ` in ${settingsStore.getAccountName(currentAccount)}` : "";
  return `No emails match “${query}”${account}`;
}

export function splitFailures(failures: ISearchFailure[]) {
  const columns = settingsStore.getCurrentColumns();
  const [board, other] = _.partition(failures, (failure) => _.includes(columns, failure.folderName));
  return { board, other };
}

export function formatFailures(failures: ISearchFailure[]): string {
  const byAccount = _.groupBy(failures, (failure) => failure.accountID);
  return _.map(byAccount, (accountFailures, accountID) => {
    const folderNames = _.uniq(_.map(accountFailures, (failure) => formatFolderName(failure.folderName)));
    return `${joinNames(folderNames)} in ${settingsStore.getAccountName(accountID)}`;
  }).join(", ");
}

// Board cards name who a thread is from, which for mail you sent is yourself
export function formatWho(thread: Thread, folderName: string): string {
  const isOutgoing = folderName === "sent" || folderName === "drafts";
  const addresses = _.uniqBy(
    isOutgoing ? thread[0].to : _.flatMap(thread, (message) => message.from),
    (address) => address.email,
  );
  const names = _.map(addresses, (address) => formatAddress(address, true)).join(", ");
  return isOutgoing ? `To: ${names || formatAddress(addresses[0], true)}` : names;
}

// The plain words of a query: its operators (from:, is:unread) and anything
// negated match on something other than the text a result shows
export function getHighlightPattern(query: string): RegExp | null {
  const terms: string[] = [];
  const tokens = query.matchAll(/(-?)(?:([a-z_]+):)?(?:"([^"]*)"?|([^\s"]+))/gi);

  for (const [token, negated, key, phrase, word] of tokens) {
    if (negated) {
      continue;
    }
    const operator = (key || "").toLowerCase();
    if (_.includes(SEARCH_OPERATORS, operator)) {
      continue;
    }
    terms.push(!operator || operator === "subject" ? phrase ?? word : token);
  }

  const patterns = _.map(
    _.orderBy(_.uniq(_.compact(terms)), (term) => term.length, "desc"),
    _.escapeRegExp,
  );
  return patterns.length > 0 ? new RegExp(`(${patterns.join("|")})`, "gi") : null;
}

// Starts the preview near the first match when it would otherwise sit too far
// along the line to be seen, and the subject doesn't already show one
export function getPreview(excerpt: string, subject: string, pattern: RegExp | null): string {
  if (!pattern || subject.search(pattern) >= 0) {
    return excerpt;
  }
  const index = excerpt.search(pattern);
  if (index < PREVIEW_VISIBLE_CHARS) {
    return excerpt;
  }
  const start = excerpt.lastIndexOf(" ", index - PREVIEW_LEAD_CHARS) + 1;
  return `…${excerpt.slice(start)}`;
}

const entityDecoder = document.createElement("textarea");

// Excerpts arrive HTML-escaped, as board cards render them as HTML
export function decodeExcerpt(excerpt: string): string {
  entityDecoder.innerHTML = excerpt;
  return entityDecoder.value;
}
