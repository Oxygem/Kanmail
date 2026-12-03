import _ from "lodash";

import { Flag } from "../../bindings/github.com/emersion/go-imap/v2/index.ts";
import { ALIAS_FOLDERS, SEARCH_EXTRA_FOLDERS } from "../constants.ts";
import { trackEvent } from "../util/analytics.ts";
import {
  getQuickFindRows,
  getResultsRows,
  getRowId,
  getTabs,
  getThreadFolder,
  hasMessage,
  ISearchRow,
  ISearchSelection,
  TAB_ALL,
} from "../util/search.ts";
import { capitalizeFirstLetter } from "../util/string.ts";
import { getThreadColumnMessageIds, getThreadFolderMessageIds } from "../util/threads.ts";
import { BaseStore } from "./base.tsx";
import { getColumnStore } from "./columns.ts";
import { Thread } from "./emails/base.ts";
import mainEmailStore from "./emails/main.ts";
import searchEmailStore, { ISearchFailure, ISearchResults } from "./emails/search.ts";
import requestStore from "./request.ts";
import settingsStore from "./settings.ts";
import threadStore from "./thread.ts";

export type SearchSurface = "quickFind" | "results";

// Selected in place of a result, to reach the Results page by keyboard
export const SEE_ALL = "see-all";

const SEARCH_DEBOUNCE_MS = 500;

export interface ISearchStoreProps extends ISearchSelection {
  query: string;
  // Quick find over the board, or the Results page in its place
  surface: SearchSurface | null;
  // A result is open in the reader, from the surface above
  threadOpen: boolean;
  tab: string;
  showOlder: boolean;

  resultsQuery: string;
  otherFolders: string[];
  failures: ISearchFailure[];
}

interface IMove {
  toFolder: string;
  fromFolders: string[];
  // The group the row stays in while the results it was moved from are showing
  onBoard?: boolean;
  state: "undoable" | "sent" | "settled";
}

interface IFieldHandlers {
  focus: () => void;
  blur: () => void;
}

function makeDefaults(): ISearchStoreProps {
  return {
    query: "",
    surface: null,
    threadOpen: false,
    selectedId: null,
    tab: TAB_ALL,
    showOlder: false,

    resultsQuery: "",
    board: [],
    other: [],
    boardPending: false,
    otherPending: false,
    otherFolders: [],
    failures: [],
  };
}

function setHiddenOnBoard(thread: Thread, folderNames: string[], hidden: boolean) {
  _.each(folderNames, (folderName) => {
    const columnStore = getColumnStore(folderName);
    if (hidden) {
      columnStore.hideThread(thread);
    } else {
      columnStore.showThread(thread);
    }
    columnStore.triggerUpdate(["threads"]);
  });
}

class SearchStore extends BaseStore {
  static storeKey = "searchStore";

  props: ISearchStoreProps;

  private field: IFieldHandlers | null = null;
  private fieldFocused = false;
  private results: ISearchResults | null = null;
  // Where each moved message went, until a search after it has settled there
  private moves = new Map<string, IMove>();
  // Bumped whenever the open thread changes, so the close of one that was
  // replaced isn't mistaken for the reader closing
  private openCount = 0;

  constructor() {
    super();

    this.props = makeDefaults();
    searchEmailStore.onResults = this.handleResults;
  }

  /* The field */

  setField = (field: IFieldHandlers | null) => {
    this.field = field;
  };

  focus = () => {
    this.field?.focus();
  };

  handleFieldFocus = () => {
    this.fieldFocused = true;

    if (this.props.surface === "quickFind" && this.props.threadOpen) {
      threadStore.close();
    }

    // Back to a query Quick find was dismissed on: what it found may have
    // moved since, so look again
    if (this.hasQuery() && !this.props.surface) {
      this.runSearch();
    }
  };

  handleFieldBlur = () => {
    this.fieldFocused = false;

    if (this.props.surface === "quickFind" && !this.props.threadOpen) {
      this.props.surface = null;
      this.triggerUpdate(["surface"]);
    }
  };

  /* The query */

  hasQuery(): boolean {
    return this.props.query.trim() !== "";
  }

  setQuery = (query: string) => {
    if (query.trim() === "") {
      this.clear();
      this.props.query = query;
      this.triggerUpdate(["query"]);
      return;
    }

    // The thread that's open may not be among what the new query finds
    if (this.props.threadOpen) {
      threadStore.close();
    }

    this.props.query = query;
    this.props.selectedId = null;
    this.props.showOlder = false;
    this.triggerUpdate(["query", "selectedId", "showOlder"]);
    this.debouncedRunSearch();
  };

  searchNow = () => {
    this.debouncedRunSearch.flush();
  };

  // Search again as the accounts or folders being searched change
  refresh = () => {
    if (this.hasQuery()) {
      this.debouncedRunSearch.cancel();
      this.runSearch();
    }
  };

  retry = () => {
    searchEmailStore.retryFailures();
  };

  clear = () => {
    const { threadOpen } = this.props;

    this.debouncedRunSearch.cancel();
    this.openCount += 1;
    this.results = null;
    this.moves.clear();
    searchEmailStore.clear();
    this.props = makeDefaults();
    this.triggerUpdate();

    if (threadOpen) {
      threadStore.close();
    }
  };

  private runSearch = () => {
    if (!this.hasQuery()) {
      return;
    }

    const query = this.props.query.trim();
    const columns = settingsStore.getCurrentColumns();
    const folderNames = _.uniq([...columns, ...SEARCH_EXTRA_FOLDERS]);
    const { currentAccount } = settingsStore.props;

    this.moves.forEach((move, accountMessageId) => {
      if (move.state === "settled") {
        this.moves.delete(accountMessageId);
      } else {
        delete move.onBoard;
      }
    });
    searchEmailStore.search(
      query,
      currentAccount ? [currentAccount] : searchEmailStore.getAccountKeys(),
      folderNames,
    );

    // The last search's results stay up until this one has some of its own,
    // where the first has nothing to show but that it's looking
    if (!this.results) {
      this.handleResults({ query, threads: [], pendingFolders: folderNames, failures: [] });
    }

    if (!this.props.surface && this.fieldFocused) {
      this.props.surface = "quickFind";
      this.triggerUpdate(["surface"]);
      trackEvent("ToolbarToggleSearch");
    }
  };

  private debouncedRunSearch = _.debounce(this.runSearch, SEARCH_DEBOUNCE_MS);

  /* Results */

  private handleResults = (results: ISearchResults) => {
    this.results = results;
    this.updateRows();
  };

  private updateRows() {
    if (!this.results) {
      return;
    }

    const { query, threads, pendingFolders, failures } = this.results;
    const columns = settingsStore.getCurrentColumns();
    const otherFolders = _.difference(SEARCH_EXTRA_FOLDERS, columns);

    const rows = _.map(threads, (thread): ISearchRow => {
      const move = this.getMove(thread);
      const folderName = move ? move.toFolder : getThreadFolder(thread, columns, otherFolders);
      const inColumn = _.includes(columns, folderName);
      return {
        id: getRowId(thread),
        thread,
        folderName,
        inColumn,
        onBoard: move?.onBoard ?? inColumn,
        busy: move ? move.state !== "settled" : false,
        inTransit: move?.state === "sent",
      };
    });
    const [board, other] = _.partition(rows, (row) => row.onBoard);

    _.assign(this.props, {
      resultsQuery: query,
      board,
      other,
      boardPending: _.some(pendingFolders, (folderName) => _.includes(columns, folderName)),
      otherPending: _.some(pendingFolders, (folderName) => !_.includes(columns, folderName)),
      otherFolders,
      failures,
    });

    if (!_.some(getTabs(this.props, otherFolders), (tab) => tab.id === this.props.tab)) {
      this.props.tab = TAB_ALL;
    }
    this.selectDefault();
    this.triggerUpdate();
  }

  getVisibleRows(): ISearchRow[] {
    const { board, other } = this.props.surface === "results"
      ? getResultsRows(this.props, this.props.tab, this.props.showOlder)
      : getQuickFindRows(this.props);
    return [...board, ...other];
  }

  getSelectedRow(): ISearchRow | undefined {
    return _.find(this.getVisibleRows(), (row) => hasMessage(row, this.props.selectedId));
  }

  // The top row is selected by default, but only once nothing still being
  // searched can land above it: from then on Enter always opens that email
  private selectDefault() {
    const { board, boardPending, otherPending, selectedId, query, resultsQuery } = this.props;

    if (selectedId === SEE_ALL || this.getSelectedRow()) {
      return;
    }
    this.props.selectedId = null;

    const topGroupResolved = !boardPending && (board.length > 0 || !otherPending);
    if (topGroupResolved && query.trim() === resultsQuery) {
      this.props.selectedId = this.getVisibleRows()[0]?.id || null;
    }
  }

  /* Selection */

  select = (id: string) => {
    if (this.props.selectedId !== id) {
      this.props.selectedId = id;
      this.triggerUpdate(["selectedId"]);
    }
  };

  moveSelection = (delta: number) => {
    const { surface, threadOpen, selectedId } = this.props;

    const ids = _.map(
      _.filter(this.getVisibleRows(), (row) => !threadOpen || !row.inTransit),
      (row) => row.id,
    );
    if (surface === "quickFind" && ids.length > 0) {
      ids.push(SEE_ALL);
    }

    const selectedRow = this.getSelectedRow();
    const index = ids.indexOf(selectedRow ? selectedRow.id : selectedId || "");
    const id = ids[index < 0 ? 0 : _.clamp(index + delta, 0, ids.length - 1)];
    if (!id || id === ids[index]) {
      return;
    }

    this.select(id);
    if (threadOpen) {
      this.openSelected();
    }
  };

  openSelected = () => {
    if (this.props.selectedId === SEE_ALL) {
      this.openResults();
      return;
    }

    const row = this.getSelectedRow();
    if (row) {
      this.openThread(row);
    }
  };

  /* Surfaces */

  openResults = () => {
    if (!this.hasQuery() || this.props.surface === "results") {
      return;
    }

    // The page takes the board's place, and with it any thread open from there
    if (threadStore.isOpen) {
      this.openCount += 1;
      this.props.threadOpen = false;
      threadStore.close();
    }

    this.debouncedRunSearch.flush();
    this.props.surface = "results";
    this.props.tab = TAB_ALL;
    this.props.showOlder = false;
    if (!this.getSelectedRow()) {
      this.props.selectedId = null;
    }
    this.selectDefault();
    this.triggerUpdate();
  };

  setTab = (tab: string) => {
    this.props.tab = tab;
    if (!this.getSelectedRow()) {
      if (this.props.threadOpen) {
        threadStore.close();
      }
      this.props.selectedId = this.getVisibleRows()[0]?.id || null;
    }
    this.triggerUpdate(["tab", "selectedId"]);
  };

  showOlder = () => {
    this.props.showOlder = true;
    this.triggerUpdate(["showOlder"]);
  };

  // Esc steps back one level: an open thread, then the search itself
  stepBack = (): boolean => {
    if (this.props.threadOpen) {
      threadStore.close();
      return true;
    }
    if (this.props.surface || this.props.query) {
      this.clear();
      return true;
    }
    return false;
  };

  /* Threads */

  openThread = (row: ISearchRow) => {
    if (row.inTransit) {
      return;
    }

    const openCount = ++this.openCount;
    const accountMessageIds = _.map(row.thread, (message) => message.accountMessageId);

    this.props.selectedId = row.id;
    this.props.threadOpen = true;
    this.triggerUpdate(["selectedId", "threadOpen"]);

    // Thread shortcuts are suspended for as long as the field has focus
    this.field?.blur();

    threadStore.open(row.thread, () => {
      if (openCount === this.openCount) {
        this.handleThreadClosed();
      }
    });

    searchEmailStore.setEmailsRead(accountMessageIds);
    searchEmailStore.processEmailChanges({});
  };

  private handleThreadClosed() {
    this.props.threadOpen = false;
    this.triggerUpdate(["threadOpen"]);

    // Quick find only shows while the field has focus
    if (this.props.surface === "quickFind") {
      this.focus();
    }
  }

  // The reader shows a snapshot of the thread, which later results can add to
  reloadThread = (row: ISearchRow) => {
    if (this.props.threadOpen) {
      threadStore.loadThread(row.thread);
    }
  };

  /* Acting on a result: its row stays, as it still matches the query */

  private getMove(thread: Thread): IMove | undefined {
    const message = _.find(thread, (message) => this.moves.has(message.accountMessageId));
    return message && this.moves.get(message.accountMessageId);
  }

  setMoving = (row: ISearchRow, toFolder: string, fromFolders = [row.folderName]) => {
    const move: IMove = { toFolder, fromFolders, onBoard: row.onBoard, state: "undoable" };
    _.each(row.thread, (message) => this.moves.set(message.accountMessageId, move));
    setHiddenOnBoard(row.thread, fromFolders, true);
    this.updateRows();
  };

  setMoveSent = (thread: Thread) => {
    const move = this.getMove(thread);
    if (move) {
      move.state = "sent";
      this.updateRows();
    }
  };

  undoMoving = (thread: Thread, fromFolders: string[]) => {
    _.each(thread, (message) => this.moves.delete(message.accountMessageId));
    setHiddenOnBoard(thread, fromFolders, false);
    this.updateRows();
  };

  // Left as it is, the row would open on a UID the move has since retired
  setMoved = (thread: Thread) => {
    const move = this.getMove(thread);
    const accountMessageIds = _.map(thread, (message) => message.accountMessageId);

    if (move && searchEmailStore.adoptMove(accountMessageIds, mainEmailStore, move.fromFolders, move.toFolder)) {
      move.state = "settled";
      searchEmailStore.processEmailChanges({});
    }
  };

  archive = (row: ISearchRow) => {
    this.moveThread(row, "archive", (folderName) =>
      folderName === "inbox" || !_.includes(ALIAS_FOLDERS, folderName),
    );
  };

  trash = (row: ISearchRow) => {
    if (this.isDeleteOnTrash(row)) {
      this.deleteThread(row);
    } else {
      this.moveThread(row, "trash", (folderName) => folderName !== "trash");
    }
  };

  isDeleteOnTrash(row: ISearchRow): boolean {
    if (row.folderName === "trash") {
      return true;
    }
    const accountSettings = settingsStore.getAccountSettings(row.thread[0].accountID);
    return accountSettings ? accountSettings.settings.deleteOnTrash : false;
  }

  private moveThread(row: ISearchRow, toFolder: string, folderFilter: (folderName: string) => boolean) {
    const { thread } = row;
    const accountID = thread[0].accountID;
    const folderUids = _.pickBy(
      getThreadFolderMessageIds(thread),
      (_uids, folderName) => folderName !== toFolder && folderFilter(folderName),
    );
    const fromFolders = _.keys(folderUids);
    if (row.busy || fromFolders.length === 0) {
      return;
    }

    const name = `Move to ${capitalizeFirstLetter(toFolder)}`;
    this.setMoving(row, toFolder, fromFolders);

    requestStore.addUndoable(
      name,
      async () => {
        this.setMoveSent(thread);

        try {
          await Promise.all(_.map(folderUids, (uids, folderName) =>
            mainEmailStore.moveEmails(accountID, uids, folderName, toFolder),
          ));
        } catch (e) {
          this.undoMoving(thread, fromFolders);
          requestStore.addError(`Failed to ${_.lowerFirst(name)}`, e);
          return;
        }

        await Promise.all(_.map([...fromFolders, toFolder], (folderName) =>
          mainEmailStore.syncFolderEmails(folderName, { accountIDs: [accountID] }),
        ));
        this.setMoved(thread);
      },
      () => this.undoMoving(thread, fromFolders),
    );
  }

  private deleteThread(row: ISearchRow) {
    const { thread } = row;
    const accountID = thread[0].accountID;
    const accountMessageIds = _.map(thread, (message) => message.accountMessageId);
    const folderUids = getThreadFolderMessageIds(thread);
    const fromFolders = _.keys(folderUids);
    if (row.busy) {
      return;
    }

    const setDeleted = (deleted: boolean) => {
      searchEmailStore.setEmailsFlag(accountMessageIds, Flag.FlagDeleted, deleted);
      searchEmailStore.processEmailChanges({});
    };
    const undo = () => {
      setDeleted(false);
      this.undoMoving(thread, fromFolders);
    };

    setDeleted(true);
    this.setMoving(row, row.folderName, fromFolders);

    requestStore.addUndoable(
      "Delete",
      async () => {
        this.setMoveSent(thread);

        try {
          await Promise.all(_.map(folderUids, (uids, folderName) =>
            mainEmailStore.deleteEmails(accountID, folderName, uids),
          ));
        } catch (e) {
          undo();
          requestStore.addError("Failed to delete", e);
          return;
        }

        _.each(accountMessageIds, (accountMessageId) => this.moves.delete(accountMessageId));
        searchEmailStore.removeEmails(accountMessageIds);
        searchEmailStore.processEmailChanges({});
        mainEmailStore.processEmailChanges({});
      },
      undo,
    );
  }

  toggleStar = async (row: ISearchRow) => {
    const { thread, folderName } = row;
    const accountID = thread[0].accountID;
    const starred = !thread.starred;
    const uids = getThreadColumnMessageIds(thread, folderName);
    if (row.busy || uids.length === 0) {
      return;
    }

    try {
      if (starred) {
        await mainEmailStore.starEmails(accountID, folderName, uids);
      } else {
        await mainEmailStore.unstarEmails(accountID, folderName, uids);
      }
    } catch (e) {
      requestStore.addError(starred ? "Failed to star" : "Failed to unstar", e);
      return;
    }

    searchEmailStore.setEmailsFlag(
      _.map(thread, (message) => message.accountMessageId),
      Flag.FlagFlagged,
      starred,
    );
    searchEmailStore.processEmailChanges({});
    mainEmailStore.processEmailChanges({});
  };
}

const searchStore = new SearchStore();
export default searchStore;
