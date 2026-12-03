import _ from "lodash";

import { EmailsService } from "../../../bindings/github.com/oxygem/kanmail/internal/services/index.ts";
import type { Email } from "../../../bindings/github.com/oxygem/kanmail/internal/types/index.ts";
import requestStore from "../request.ts";
import settingsStore from "../settings.ts";
import BaseEmails, { Thread } from "./base.ts";

export interface ISearchFailure {
  accountID: string;
  folderName: string;
}

export interface ISearchResults {
  query: string;
  threads: Thread[];
  pendingFolders: string[];
  failures: ISearchFailure[];
}

// Holds the emails matching the current search, threaded like any others but
// published as one list of results rather than into the board's columns.
class SearchEmails extends BaseEmails {
  onResults: (results: ISearchResults) => void = _.noop;

  private query = "";
  // Bumped on every search so in-flight requests from a superseded one can be
  // detected and dropped rather than polluting the results
  private generation = 0;
  // One entry per request still in flight, so a folder is named once for each
  // account searching it
  private pendingFolders: string[] = [];
  private failures: ISearchFailure[] = [];
  // The previous search's results stay published until this one has heard
  // back from the local cache, rather than flashing empty in between
  private hasResults = false;

  search(query: string, accountIDs: string[], folderNames: string[]) {
    this.clear();
    this.query = query;

    _.each(folderNames, (folderName) => {
      _.each(accountIDs, (accountID) => this.searchAccountFolder(accountID, folderName));
    });
  }

  clear() {
    this.generation += 1;
    this.reset();
    this.query = "";
    this.pendingFolders = [];
    this.failures = [];
    this.hasResults = false;
  }

  retryFailures() {
    const failures = this.failures;
    this.failures = [];
    _.each(failures, ({ accountID, folderName }) => this.searchAccountFolder(accountID, folderName));
    this.processEmailChanges({ forceProcess: true });
  }

  // A moved message has a new UID the search knows nothing of, where the store
  // that synced the folder it went to does. False until that store has it.
  adoptMove(accountMessageIds: string[], source: BaseEmails, fromFolders: string[], toFolder: string): boolean {
    const moved = _.filter(
      _.compact(_.map(accountMessageIds, (id) => this.emails.get(id))),
      (message) => _.some(fromFolders, (folderName) => _.has(message.folderUids, folderName)),
    );
    const sourceCopies = _.map(moved, (message) => source.emails.get(message.accountMessageId));
    if (!_.every(sourceCopies, (copy) => _.isNumber(copy?.folderUids[toFolder]))) {
      return false;
    }

    _.each(moved, (message, i) => {
      const folderUids = sourceCopies[i]!.folderUids;

      // Copied rather than moved, it's still where it was as well
      _.each(_.reject(fromFolders, (folderName) => _.has(folderUids, folderName)), (folderName) => {
        this.deleteEmailFromAccountFolder(message.accountID, folderName, message.folderUids[folderName]);
        delete message.folderUids[folderName];
      });
      message.folderUids[toFolder] = folderUids[toFolder];
      message.folderUidsVersion += 1;
      this.setEmailForAccountFolder(message.accountID, toFolder, message);
      this.dirtyAccounts.add(message.accountID);
    });
    return true;
  }

  // Deleted for good, there's nothing left to list
  removeEmails(accountMessageIds: string[]) {
    _.each(_.compact(_.map(accountMessageIds, (id) => this.emails.get(id))), (message) => {
      _.each({ ...message.folderUids }, (uid, folderName) =>
        this.deleteEmailsFromAccountFolder(message.accountID, folderName, [uid]),
      );
    });
  }

  private async searchAccountFolder(accountID: string, folderName: string) {
    const generation = this.generation;
    const isCurrent = () => generation === this.generation;

    const addResults = (emails: (Email | null)[]) => {
      if (isCurrent() && emails.length > 0) {
        this.addEmailsToAccountFolder(accountID, folderName, emails);
      }
    };

    this.pendingFolders.push(folderName);

    // Local-first: instant results from the SQLite cache render while the
    // authoritative server search runs. Failures here are non-fatal.
    const cachedRequest = EmailsService.SearchCachedAccountFolderEmails(accountID, folderName, this.query)
      .then(addResults)
      .catch((e) => requestStore.addError("Failed to search cached emails", e, { silent: true }))
      .then(() => {
        if (isCurrent()) {
          this.hasResults = true;
          this.processEmailChanges({ forceProcess: true });
        }
      });

    try {
      if (!settingsStore.props.system.disableRemoteSearch) {
        addResults(await requestStore.doFetchRequest(
          `Search & fetch emails from ${settingsStore.getAccountName(accountID)}/${folderName}`,
          EmailsService.SearchAccountFolderEmails(accountID, folderName, this.query),
        ));
      }
    } catch (e) {
      // Shown beside the results it's missing from, so kept out of the error list
      requestStore.addError("Failed to search emails", e, { silent: true });
      if (isCurrent()) {
        this.failures.push({ accountID, folderName });
      }
    }

    await cachedRequest;

    if (isCurrent()) {
      this.pendingFolders.splice(this.pendingFolders.indexOf(folderName), 1);
      this.processEmailChanges({ forceProcess: true });
    }
  }

  protected publishThreads(folderEmails: Map<string, Thread[]>) {
    if (!this.hasResults) {
      return;
    }

    // A thread is listed under every folder it has a message in
    const threads = new Map<string, Thread>();
    folderEmails.forEach((folderThreads) => {
      _.each(folderThreads, (thread) => threads.set(thread.hash, thread));
    });

    this.onResults({
      query: this.query,
      threads: _.orderBy(Array.from(threads.values()), (thread) => thread.latestTimestamp, "desc"),
      pendingFolders: _.uniq(this.pendingFolders),
      failures: [...this.failures],
    });
  }
}

const searchEmailStore = new SearchEmails();
export default searchEmailStore;
