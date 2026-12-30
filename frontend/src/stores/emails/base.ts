import _ from "lodash";
import ReactDOM from "react-dom";

import { Flag } from "../../../bindings/github.com/emersion/go-imap/v2/index.ts";
import { PaginateOptions } from "../../../bindings/github.com/oxygem/kanmail/internal/emails/index.ts";
import { EmailsService } from "../../../bindings/github.com/oxygem/kanmail/internal/services/index.ts";
import type { Email } from "../../../bindings/github.com/oxygem/kanmail/internal/types/index.ts";
import { ALIAS_FOLDERS } from "../../constants.ts";
import {
  getColumnMetaStore,
  getColumnStore,
  getColumnStoreKeys,
} from "../../stores/columns.ts";
import requestStore from "../../stores/request.ts";
import settingsStore from "../../stores/settings.ts";
import { messageThreader } from "../../threading.js";
import { debounceCollect } from "../../util/debounce.ts";

function isEmailUnread(email) {
  return !_.includes(email.flags, "\\Seen");
}

function getEmailMessageId(folderName, email) {
  // Message ID is optional in IMAP
  if (email.messageId) {
    return email.messageId;
  }

  console.warn("Email with no message ID!", email);
  return `folder-${folderName}-${email.uid}`;
}

export interface IEmail extends Email {
  hash: string;
  accountMessageId: string;
  folderUids: {
    [_: string]: number
  };
  // Bumped whenever folderUids is mutated so consumers can detect changes with a
  // scalar compare rather than deep-comparing the (shared, mutated-in-place) object.
  folderUidsVersion: number;
  originalReferences: string[];
  // Lazily cached `new Date(date).getTime()` - see getEmailTimestamp
  dateTimestamp?: number;
  // App-generated welcome guide message: exists only on this device, never in
  // any mailbox, so anything that would hit the backend (reply/move/fetch)
  // must be suppressed for it.
  welcome?: boolean;
}

function getEmailTimestamp(email: IEmail): number {
  if (email.dateTimestamp === undefined) {
    email.dateTimestamp = new Date(email.date).getTime();
  }
  return email.dateTimestamp;
}

export interface Thread extends Array<IEmail> {
  hash: string;
  archived: boolean;
  starred: boolean;
  unread: boolean;
  deleted: boolean;
  allFolderNames: string[];
  allFlags: string[];
  isIncoming: boolean;
  mergedThreads: number;
  latestTimestamp: number;
}

export function makeThread(messages: IEmail[]): Thread {
  // @ts-ignore
  const thread: Thread = _.orderBy(messages, getEmailTimestamp, "desc");

  // The hash becomes the key in react so must be unique per thread,
  // but also not change as new emails come in, so we use the *oldest*
  // thread message.
  thread.hash = thread[thread.length - 1].accountMessageId;
  thread.latestTimestamp = getEmailTimestamp(thread[0]);

  const allSeen: boolean[] = [];
  const allDeleted: boolean[] = [];

  let allFolderNames: string[] = [];
  let allFlags: string[] = [];

  _.each(messages, (message) => {
    allFolderNames = _.concat(allFolderNames, _.keys(message.folderUids));

    allFlags = _.concat(allFlags, message.flags);

    allSeen.push(_.includes(message.flags, Flag.FlagSeen));
    allDeleted.push(_.includes(message.flags, Flag.FlagDeleted));
  });

  allFolderNames = _.uniq(allFolderNames).sort();
  allFlags = _.uniq(allFlags);

  thread.archived = !_.includes(allFolderNames, "inbox");
  thread.starred = _.includes(allFlags, Flag.FlagFlagged);
  thread.unread = _.includes(allSeen, false);
  thread.deleted = !_.includes(allDeleted, false);

  // Also store the list of all folder names and flags for the thread
  thread.allFolderNames = allFolderNames;
  thread.allFlags = allFlags;

  return thread;
}

function mergeSingleSenderThreads(
  folderEmails: Map<string, Thread[]>
): Map<string, Thread[]> {
  const newFolderEmails: Map<string, Thread[]> = new Map();

  folderEmails.forEach((threads: Thread[], folderName: string) => {
    const senderToSingleThreads: { [_: string]: Thread[] } = {};
    const otherThreads: Thread[] = [];

    _.each(threads, (thread: Thread) => {
      if (thread.length > 1) {
        otherThreads.push(thread);
        return;
      }

      const accountKey = thread[0].accountID;
      const subject = thread[0].subject.match(/\[.*\]/) || thread[0].subject;
      const from_ = _.map(thread[0].from, (address) => address.email);
      const threadKey = `${accountKey}-${from_}-${subject}-${thread.allFolderNames}`;
      if (!senderToSingleThreads[threadKey]) {
        senderToSingleThreads[threadKey] = [];
      }
      senderToSingleThreads[threadKey].push(thread);
    });

    _.each(senderToSingleThreads, (singleThreads: Thread[]) => {
      // Ensure the threads are in date-reverse order, matching other threads
      singleThreads = _.orderBy(
        singleThreads,
        (thread) => thread.latestTimestamp,
        "desc"
      );

      // We want the first thread object to be the "base" of this thread as this
      // contains all the special values we assigned above (unread, etc).
      let newThread: Thread | undefined;
      _.each(singleThreads, (singleThread) => {
        if (!newThread) {
          newThread = makeThread(_.clone(singleThread));
        } else {
          _.each(singleThread, (message) => newThread!.push(message));
        }
      });

      if (singleThreads.length > 1) {
        newThread!.mergedThreads = singleThreads.length;
      }
      otherThreads.push(newThread!);
    });

    newFolderEmails.set(folderName, otherThreads);
  });

  return newFolderEmails;
}

export interface ISyncOptions {
  forceProcess: boolean;
  accountIDs: string[];
  query: string; // TODO
}

export interface IPaginateOptions extends PaginateOptions {
  reset: boolean;
  forceProcess: boolean;
  accountIDs: string[];
}

// Global store that fetches and manages all emails loaded in the frontend.
// Note that this does *not* inherit from BaseStore as it should not be
// subscribed to by components - that's ColumnStore's job.
export default class BaseEmails {
  processEmailChanges: (options: Partial<ISyncOptions>) => void;
  emails: Map<string, IEmail>;
  // accountFolderUidToEmail: Map<string, Map<string, IEmail>>;
  accountFolderUidToEmail: {
    [_: string]: {
      [_: string]: IEmail,
    },
  }
  // Plain nested object of folder -> account -> pagination meta (declared and
  // used with object indexing - never as a Map)
  meta: { [folderName: string]: { [accountKey: string]: any } };
  referencedMessageIDs: Set<string>;
  // Accounts whose emails/flags changed since the last process - only these
  // are re-threaded, others reuse their cached threads
  dirtyAccounts: Set<string>;
  accountFolderThreads: Map<string, Map<string, Thread[]>>;

  constructor() {
    // Initialise emails/meta objects
    this.reset();

    this.processEmailChanges = debounceCollect(this._processEmailChanges, 250);
  }

  getAccountKeys() {
    // Accounts without an ID aren't saved yet, so the backend has no such account
    return _.compact(_.map(settingsStore.props.accounts, (account) => account.id));
  }

  getAccountEmails() {
    return _.reduce(
      settingsStore.props.accounts,
      (memo: string[], account) => {
        _.each(account.contacts, contact => {
          memo.push(contact.email);
        })
        return memo;
      },
      [],
    );
  }

  getAccountsById() {
    return _.reduce(
      settingsStore.props.accounts,
      (memo, account) => {
        memo[account.id] = account;
        return memo;
      },
      {}
    );
  }

  /*
        Functions to be implemented by child classes.
    */

  syncFolderEmails(folderName: string, options: Partial<ISyncOptions>): Promise<void> {
    throw new Error("Not implemented!!");
  }

  getFolderEmails(folderName: string, options: Partial<IPaginateOptions>): Promise<void> {
    throw new Error("Not implemented!!");
  }

  onShowFolder(folderName: string): void {
    throw new Error("Not implemented!!");
  }

  onScrollFolder(folderName: string, allAccounts: boolean, accountIDs?: string[]): void {
    throw new Error("Not implemented!!");
  }

  async searchReferences(accountKey: string, unreferencedAccountMessageIDs: Set<string>) {}
  async findMessageIDs(accountKey: string, messageIDs: Set<string>) {}

  /*
        Generic email handling/store methods.
    */

  reset() {
    // Map of <account>-<messageId> -> email message object
    // used everywhere as a reference to a single email (not thread)
    this.emails = new Map();

    // Map of <account>-<folder> -> <uid> -> email message object
    // used in store only to translate from UID returns -> email objects
    this.accountFolderUidToEmail = {};

    // Map of folder -> account -> meta
    this.meta = {};

    this.referencedMessageIDs = new Set<string>();

    this.dirtyAccounts = new Set();
    this.accountFolderThreads = new Map();
  }

  setMetaForAccountFolder(accountKey, folderName, meta) {
    if (!this.meta[folderName]) {
      this.meta[folderName] = {};
    }

    this.meta[folderName][accountKey] = meta;
  }

  getMetaForAccountFolder(accountKey: string, folderName: string) {
    return (this.meta[folderName] || {})[accountKey];
  }

  // The date down to which a folder's emails are complete: every account still
  // having more emails (not exhausted) has paginated at least this far back.
  // Threads older than this may be missing messages from accounts that haven't
  // loaded that far yet. Null when no account has pagination meta (eg search).
  getFolderDateWatermark(folderName: string): Date | null {
    const accountIDs = settingsStore.props.currentAccount
      ? [settingsStore.props.currentAccount]
      : this.getAccountKeys();

    let watermark: Date | null = null;
    const now = new Date();

    _.each(accountIDs, (accountID) => {
      const meta = this.getMetaForAccountFolder(accountID, folderName);
      if (!meta || meta.exhausted || !meta.lastSentDate) {
        return;
      }
      const frontier = new Date(meta.lastSentDate);
      // A future date means the backend hasn't sent anything yet (it
      // initializes to now+24h), don't block rendering on it
      if (frontier > now) {
        return;
      }
      if (!watermark || frontier > watermark) {
        watermark = frontier;
      }
    });

    return watermark;
  }

  getAccountFolderKey(accountID: string, folderName: string): string {
    return `${accountID}-${folderName}`;
  }

  getAccountFolder(accountID: string, folderName: string): { [_: string]: IEmail } {
    const key = this.getAccountFolderKey(accountID, folderName);
    if (!this.accountFolderUidToEmail[key]) {
      this.accountFolderUidToEmail[key] = {};
    }
    return this.accountFolderUidToEmail[key];
  }

  setEmailForAccountFolder(accountKey, folderName, email) {
    this.getAccountFolder(accountKey, folderName)[
      email.folderUids[folderName]
    ] = email;
  }

  getEmailFromAccountFolder(accountKey, folderName, uid) {
    return this.getAccountFolder(accountKey, folderName)[uid];
  }

  deleteEmailFromAccountFolder(accountKey, folderName, uid) {
    const accountFolder = this.getAccountFolder(accountKey, folderName);
    delete accountFolder[uid];
  }

  deleteEmailsFromAccountFolder(accountKey, folderName, uids) {
    console.debug(
      `Deleting ${uids.length} emails from ${accountKey}/${folderName}`
    );

    this.dirtyAccounts.add(accountKey);

    _.each(uids, (uid) => {
      const message = this.getEmailFromAccountFolder(
        accountKey,
        folderName,
        uid
      );

      if (!message) {
        console.warn(
          `Email not found - already deleted?: ${accountKey}/${folderName}/${uid}!`
        );
        return;
      }

      // Only remove the folder mapping if it still points at the UID being
      // deleted - a stale index entry must not strip the email's current UID
      if (String(message.folderUids[folderName]) === String(uid)) {
        delete message.folderUids[folderName];
        message.folderUidsVersion += 1;

        // Gmail also lists drafts in All Mail (our archive), and that copy goes
        // with the draft. Elsewhere an archived draft is a real move, so keep it.
        const archiveUid = message.folderUids.archive;
        if (
          folderName === "drafts" &&
          archiveUid !== undefined &&
          settingsStore.getAccountSettings(accountKey)?.imapSettings.host === "imap.gmail.com"
        ) {
          delete message.folderUids.archive;
          this.deleteEmailFromAccountFolder(accountKey, "archive", archiveUid);
        }

        // If the email is in no folders, delete from global emails
        if (_.keys(message.folderUids).length === 0) {
          this.emails.delete(message.accountMessageId);
        }
      }

      this.deleteEmailFromAccountFolder(accountKey, folderName, uid);
    });
  }

  addEmailsToAccountFolder(accountKey: string, folderName: string, emails: (Email | null)[]) {
    console.debug(
      `Adding ${emails.length} emails to ${accountKey}/${folderName}`
    );

    this.dirtyAccounts.add(accountKey);

    const missingMessageIDs = new Set<string>();
    const unreferencedAccountMessageIDs = new Set<string>();
    const accountMessageIds: string[] = [];

    _.each(emails, (email: IEmail) => {
      // Get the account-unique messageID
      const accountMessageId = `${accountKey}-${getEmailMessageId(
        folderName,
        email
      )}`;
      accountMessageIds.push(accountMessageId);

      // We've already seen this email? Simply merge it's folderUids
      const existingEmail = this.emails.get(accountMessageId);
      if (existingEmail) {
        // Only bump the version when the UID for this folder actually changes,
        // so re-adding already-known emails doesn't force spurious re-renders.
        const previousUid = existingEmail.folderUids[folderName];
        if (previousUid !== email.uid) {
          // Drop the index entry for the old UID - left behind, a later delete
          // of it would strip the folder mapping now held under the new one.
          // Only when it still points at *this* email: when UIDs shuffle within
          // one batch another email may have already claimed that slot.
          if (
            previousUid !== undefined &&
            this.getEmailFromAccountFolder(accountKey, folderName, previousUid) === existingEmail
          ) {
            this.deleteEmailFromAccountFolder(accountKey, folderName, previousUid);
          }
          existingEmail.folderUids[folderName] = email.uid;
          existingEmail.folderUidsVersion += 1;
        }

        email = existingEmail;

        // New email - setup it's folderUids and so on
      } else {
        // email.account = accountsByName[accountKey];
        email.accountMessageId = accountMessageId;
        email.folderUids = {
          [folderName]: email.uid,
        };
        email.folderUidsVersion = 0;

        // Fix references to have account name prefixed
        email.originalReferences = email.references;
        email.references = _.map(
          email.references,
          (reference) => {
            const ref = `${accountKey}-${reference}`;

            // Track that this message ID has been referenced
            this.referencedMessageIDs.add(ref);

            // Try to find the message ID in the account if we've not got it
            if (!this.emails.has(ref)) {
              missingMessageIDs.add(reference);
            }

            return ref;
          }
        );
        // Remove from missing message IDs if was previously added
        missingMessageIDs.delete(email.messageId);
        // Add the email to the global map
        this.emails.set(accountMessageId, email);
      }

      this.setEmailForAccountFolder(accountKey, folderName, email);
    });

    // Loop each message ID processed above and find ones that have no reference
    _.each(accountMessageIds, (accountMessageId: string) => {
      if (!this.referencedMessageIDs.has(accountMessageId)) {
        unreferencedAccountMessageIDs.add(accountMessageId);
      }
    })

    // Find any missing message IDs (which will recursively call addEmailsToAccountFolder)
    if (missingMessageIDs.size > 0) {
      this.findMessageIDs(accountKey, missingMessageIDs)
    }

    // Find any messages in response to emails with no thread parent *only non-main columns*
    if (unreferencedAccountMessageIDs.size > 0 && !_.includes(ALIAS_FOLDERS, folderName)) {
      this.searchReferences(accountKey, unreferencedAccountMessageIDs);
    }
  }

  handleSearchOrFindEmails(accountKey, emails: (Email | null)[]) {
    if (emails.length === 0) {
      return
    }

    const folderToEmails: { [_: string]: Email[] } = {};

    _.each(emails, (email, msgID) => {
      email = email!;
      if (!folderToEmails[email.folderName]) {
        folderToEmails[email.folderName] = [];
      }
      folderToEmails[email.folderName].push(email);
    });

    _.each(folderToEmails, (emails, folder) => {
      this.addEmailsToAccountFolder(accountKey, folder, emails)
    });

    this.processEmailChanges({});
  }

  async moveEmails(accountKey, messageUids, oldColumn, newColumn) {
    /*
            Move emails between folders but don't trigger updates.
        */

    if (oldColumn === newColumn) {
      console.debug("Not moving emails to the same folder!");
      return;
    }

    await requestStore.doPushRequest(
      `Moving ${messageUids.length} messages from \
      "${settingsStore.getAccountName(accountKey)}/${oldColumn}" -> \
      "${settingsStore.getAccountName(accountKey)}/${newColumn}"`,
      EmailsService.MoveAccountFolderEmails(accountKey, oldColumn, newColumn, messageUids),
    )
  };

  async copyEmails(accountKey, messageUids, oldColumn, newColumn) {
    /*
            Copy emails between folders but don't trigger updates.
        */

    if (oldColumn === newColumn) {
      console.debug("Not copying emails to the same folder!");
      return;
    }

    await requestStore.doPushRequest(
      `Copying ${messageUids.length} messages from \
      "${settingsStore.getAccountName(accountKey)}/${oldColumn}" -> \
      "${settingsStore.getAccountName(accountKey)}/${newColumn}"`,
      EmailsService.CopyAccountFolderEmails(accountKey, oldColumn, newColumn, messageUids),
    )
  };

  async starEmails(accountKey, folderName, messageUids) {
    /*
            Star emails in a given folder but don't trigger any updates.
        */

    await requestStore.doPushRequest(
      `Starring ${messageUids.length} messages in ${settingsStore.getAccountName(accountKey)}/${folderName}`,
      EmailsService.FlagAccountFolderEmails(accountKey, folderName, messageUids),
    )

    _.each(messageUids, (uid) => {
      const email = this.getEmailFromAccountFolder(
        accountKey,
        folderName,
        uid
      );

      // The email may have gone from the store while the request was in flight
      if (email && !_.includes(email.flags, Flag.FlagFlagged)) {
        email.flags.push(Flag.FlagFlagged);
        this.dirtyAccounts.add(accountKey);
      }
    });
  }

  async unstarEmails(accountKey, folderName, messageUids) {
    /*
            Unstar emails in a given folder but don't trigger any updates.
        */

    await requestStore.doPushRequest(
      `Unstarring ${messageUids.length} messages in ${settingsStore.getAccountName(accountKey)}/${folderName}`,
      EmailsService.UnflagAccountFolderEmails(accountKey, folderName, messageUids),
    )

    _.each(messageUids, (uid) => {
      const email = this.getEmailFromAccountFolder(
        accountKey,
        folderName,
        uid
      );

      if (!email) {
        return;
      }

      email.flags = _.without(email.flags, Flag.FlagFlagged);
      this.dirtyAccounts.add(accountKey);
    });
  }

  async deleteEmails(accountKey, folderName, messageUids) {
    /*
            Delete emails in a given folder but don't trigger any updates.
        */

    await requestStore.doPushRequest(
      `Deleting ${messageUids.length} messages in ${settingsStore.getAccountName(accountKey)}/${folderName}`,
      EmailsService.DeleteAccountFolderEmails(accountKey, folderName, messageUids)
    );

    _.each(messageUids, (uid) => {
      const email = this.getEmailFromAccountFolder(
        accountKey,
        folderName,
        uid
      );

      // The email may have gone from the store while the request was in flight
      if (email && !_.includes(email.flags, Flag.FlagDeleted)) {
        email.flags.push(Flag.FlagDeleted);
        this.dirtyAccounts.add(accountKey);
      }
    });
  }

  setEmailsReadByUid(accountKey, folderName, messageUids) {
    const accountFolder = this.getAccountFolder(accountKey, folderName);
    const accountMessageIds = _.compact(
      _.map(messageUids, (uid) => accountFolder[uid]?.accountMessageId)
    );
    this.setEmailsRead(accountMessageIds);
  }

  setEmailsRead(accountMessageIds) {
    /*
            Set emails as read in the store only and don't push updates.
        */

    console.debug(`Marking ${accountMessageIds.length} emails as read`);

    _.each(accountMessageIds, (messageId) => {
      const email = this.emails.get(messageId);

      if (email && isEmailUnread(email)) {
        email.flags.push(Flag.FlagSeen);
        this.dirtyAccounts.add(email.accountID);
      }
    });
  }

  setEmailsUnreadByUid(accountKey, folderName, messageUids) {
    const accountFolder = this.getAccountFolder(accountKey, folderName);
    const accountMessageIds = _.compact(
      _.map(messageUids, (uid) => accountFolder[uid]?.accountMessageId)
    );
    this.setEmailsUnread(accountMessageIds);
  }

  setEmailsUnread(accountMessageIds) {
    /*
            Set emails as unread in the store only and don't push updates.
        */

    console.debug(`Marking ${accountMessageIds.length} emails as unread`);

    _.each(accountMessageIds, (messageId) => {
      const email = this.emails.get(messageId);

      if (email && !isEmailUnread(email)) {
        email.flags = _.without(email.flags, Flag.FlagSeen);
        this.dirtyAccounts.add(email.accountID);
      }
    });
  }

  // Set or clear a flag in the store only, without pushing updates
  setEmailsFlag(accountMessageIds: string[], flag: Flag, isSet: boolean) {
    _.each(accountMessageIds, (messageId) => {
      const email = this.emails.get(messageId);

      if (email && _.includes(email.flags, flag) !== isSet) {
        email.flags = isSet ? [...email.flags, flag] : _.without(email.flags, flag);
        this.dirtyAccounts.add(email.accountID);
      }
    });
  }

  // Thread a single account's emails into a folder name -> threads map.
  // Threading never crosses accounts: message references and the subject
  // table are both account-prefixed.
  makeAccountFolderThreads(emails: IEmail[]): Map<string, Thread[]> {
    const threader = messageThreader();

    // Make the initial ID/reference based threads
    const rootThread = threader.thread(emails);

    // Now make the subject -> thread mapping (and group by subject where
    // does not work [mising messages]).
    // TODO: make this work but not group messages w/same top-level subject
    if (settingsStore.props.system.groupThreadsBySubject) {
      threader.groupBySubject(rootThread);
    }

    const folderEmails: Map<string, Thread[]> = new Map();

    _.each(rootThread.children, (messageContainer) => {
      const messages = messageContainer.flattenChildren() || [];

      if (messageContainer.message) {
        messages.push(messageContainer.message);
      }

      // Sort the thread messages by date
      const thread = makeThread(messages);

      // Push the sorted messages (the thread) into the folder/column list
      _.each(thread.allFolderNames, (folderName) => {
        if (!folderEmails.has(folderName)) {
          folderEmails.set(folderName, []);
        }

        folderEmails.get(folderName)!.push(thread);
      });
    });

    // EXPERIMENTAL!
    // Now merge single threads from the same sender
    if (settingsStore.props.system.groupSingleSenderThreads) {
      return mergeSingleSenderThreads(folderEmails);
    }

    return folderEmails;
  }

  _processEmailChanges(opts: Partial<ISyncOptions>[][] = []) {
    /*
      Turn our single global list of emails into threads and assign to
      folders, publishing the result. Only accounts flagged dirty since the
      last process are re-threaded, other accounts reuse their cached threads.
    */

    if (opts.length > 0) {
      console.debug("Debounced process email changes", opts);
    }

    const options: Partial<ISyncOptions> = {};

    _.each(opts, opt => {
      if (opt[0].forceProcess) {
        options.forceProcess = true
      };
    })

    const processStart = performance.now();

    const emailsByAccount: Map<string, IEmail[]> = new Map();
    this.emails.forEach((email) => {
      let accountEmails = emailsByAccount.get(email.accountID);
      if (!accountEmails) {
        accountEmails = [];
        emailsByAccount.set(email.accountID, accountEmails);
      }
      accountEmails.push(email);
    });

    // Cleanup cached threads for accounts that no longer have any emails
    this.accountFolderThreads.forEach((_threads, accountKey) => {
      if (!emailsByAccount.has(accountKey)) {
        this.accountFolderThreads.delete(accountKey);
      }
    });

    let threadedCount = 0;
    emailsByAccount.forEach((accountEmails, accountKey) => {
      if (
        !options.forceProcess &&
        !this.dirtyAccounts.has(accountKey) &&
        this.accountFolderThreads.has(accountKey)
      ) {
        return;
      }
      threadedCount += accountEmails.length;
      this.accountFolderThreads.set(
        accountKey,
        this.makeAccountFolderThreads(accountEmails)
      );
    });
    this.dirtyAccounts.clear();

    // Merge the per-account maps into folder name -> emails (list of threads)
    const folderEmails: Map<string, Thread[]> = new Map();
    this.accountFolderThreads.forEach((accountFolderThreads) => {
      accountFolderThreads.forEach((threads, folderName) => {
        const existing = folderEmails.get(folderName);
        if (existing) {
          existing.push(...threads);
        } else {
          folderEmails.set(folderName, [...threads]);
        }
      });
    });

    const processTaken = (performance.now() - processStart).toFixed(2);

    const renderStart = performance.now();

    ReactDOM.unstable_batchedUpdates(() => this.publishThreads(folderEmails, options));

    const renderTaken = (performance.now() - renderStart).toFixed(2);
    console.info(
      `${threadedCount}/${this.emails.size} emails (re)threaded in ${processTaken}ms and rendered in ${renderTaken}ms`
    );

    this.onProcessedEmailChanges(folderEmails);
  }

  protected publishThreads(folderEmails: Map<string, Thread[]>, options: Partial<ISyncOptions>): void {
    _.each(getColumnStoreKeys(), (columnName) => {
      const store = getColumnStore(columnName);
      const metaStore = getColumnMetaStore(columnName);

      let threads = folderEmails.get(columnName) || [];
      // Trash is a special case - we don't actually want the entire thread but only the
      // trashed messages within. The thread still needs to exist so we can show trashed
      // messages within threads in other folders.
      if (columnName === "trash") {
        threads = _.map(threads, (thread) =>
          makeThread(
            // @ts-ignore
            _.clone(_.filter(thread, (msg) => msg.folderUids["trash"]))
          )
        );
      }

      // Only render threads down to the column's date watermark - anything
      // older may be incomplete and would later insert *above* the user's
      // scroll position as other accounts paginate that far back.
      const watermark = this.getFolderDateWatermark(columnName);
      if (watermark) {
        const watermarkTime = watermark.getTime();
        threads = _.filter(
          threads,
          (thread) => thread.latestTimestamp >= watermarkTime
        );
      }

      // Always update the main column
      const forceProcess = options.forceProcess || false;

      // Push to the column and meta stores
      store.setThreads(threads, { ...options, forceProcess });
      _.each(this.meta[columnName], (meta, accountKey) =>
        metaStore.setAccountMeta(accountKey, meta)
      );
    });
  }

  protected onProcessedEmailChanges(_folderEmails: Map<string, Thread[]>): void {
    // Override in subclass.
  }
}
