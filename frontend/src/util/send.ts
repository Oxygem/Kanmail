import _ from "lodash";

import { AppService } from "../../bindings/github.com/oxygem/kanmail/internal/services/index.ts";
import { Address, AccountSettings } from "../../bindings/github.com/oxygem/kanmail/internal/types/index.ts";
import { safeDocumentFromHtml } from "./html.ts";
import { formatAddress, formatLongDate } from "./string.ts";

export interface AccountAddressOption {
  value: [string, Address];
  label: string;
}

export interface AddressOption {
  value: Address;
  label: string;
}

// Deterministic accent colour for an account / recipient, derived from a string
// so any account name or email gets a stable, theme-agnostic colour.
export function stringToHue(value: string): number {
  let hash = 0;
  for (let i = 0; i < value.length; i++) {
    hash = value.charCodeAt(i) + ((hash << 5) - hash);
    hash = hash & hash;
  }
  return Math.abs(hash) % 360;
}

export function stringToColor(value: string): string {
  return `hsl(${stringToHue(value)}, 58%, 48%)`;
}

export function avatarInitial(value: string): string {
  const trimmed = (value || "").trim();
  return trimmed ? trimmed[0].toUpperCase() : "?";
}

export function getAccountContactOptions(account: AccountSettings): AccountAddressOption[] {
  if (account.contacts && account.contacts.length > 0) {
    return account.contacts.map(addr => ({
      value: [account.id, addr],
      label: formatAddress(addr),
    }));
  }

  const addr = new Address({
    name: "",
    email: account.smtpSettings.username,
  });

  return [{
    value: [account.id, addr],
    label: formatAddress(addr),
  }];
}

export function toAddressOptions(addresses: Address[]): AddressOption[] {
  return _.map(addresses, address => ({
    value: address,
    label: formatAddress(address),
  }));
}

export interface ReplyMessage {
  from: Address[];
  to: Address[];
  cc: Address[];
  replyTo: Address[];
}

export interface ReplyRecipients {
  to: Address[];
  cc: Address[];
}

export const addressKey = (address: Address): string => (address?.email || "").trim().toLowerCase();

export function getAccountEmails(account?: AccountSettings | null): Set<string> {
  const emails = new Set<string>();
  if (!account) {
    return emails;
  }

  _.each(account.contacts, contact => {
    const key = addressKey(contact);
    if (key) {
      emails.add(key);
    }
  });

  _.each([account.imapSettings?.username, account.smtpSettings?.username], username => {
    const key = (username || "").trim().toLowerCase();
    if (key.includes("@")) {
      emails.add(key);
    }
  });

  return emails;
}

/*
    Recipients for a reply: the sender (Reply-To when set, the From address otherwise).
    Reply all keeps everyone else on the original To/Cc lines, minus our own addresses
    so we never reply to ourselves. Bcc is never included, that would reveal who was on it.
*/
export function buildReplyRecipients(
  message: ReplyMessage,
  isReplyAll: boolean,
  account?: AccountSettings | null,
): ReplyRecipients {
  const seen = new Set<string>();
  const collect = (addresses: Address[], exclude: Set<string>) =>
    _.filter(addresses, address => {
      const key = addressKey(address);
      if (!key || seen.has(key) || exclude.has(key)) {
        return false;
      }
      seen.add(key);
      return true;
    });

  const ownEmails = getAccountEmails(account);
  const sender = message.replyTo && message.replyTo.length > 0 ? message.replyTo : message.from;

  // Replying to our own message follows up with whoever it went to
  const isOwnMessage = sender.length > 0 && _.every(sender, address => ownEmails.has(addressKey(address)));
  if (isOwnMessage) {
    const to = collect(message.to, ownEmails);
    if (to.length > 0) {
      return { to, cc: isReplyAll ? collect(message.cc, ownEmails) : [] };
    }
  }

  // Never exclude the sender, so mail we only sent to ourselves still has a recipient
  const to = collect(sender, new Set());

  if (!isReplyAll) {
    return { to, cc: [] };
  }

  return {
    to: to.concat(collect(message.to, ownEmails)),
    cc: collect(message.cc, ownEmails),
  };
}

// Whether reply all would reach anyone a plain reply wouldn't
export function hasReplyAllRecipients(
  message: ReplyMessage,
  account?: AccountSettings | null,
): boolean {
  const reply = buildReplyRecipients(message, false, account);
  const replyAll = buildReplyRecipients(message, true, account);
  return replyAll.to.length + replyAll.cc.length > reply.to.length;
}

export interface QuotedMessage {
  date: string;
  from: Address[];
}

// The quoted original, rendered below the signature on replies and forwards
export function buildQuotedContent(message: QuotedMessage, bodyHtml: string): string {
  const sender = formatAddress(message.from[0]);
  const date = formatLongDate(message.date);
  const title = date ? `On ${date}, ${sender} wrote:` : `${sender} wrote:`;
  return `${title}<blockquote>${safeDocumentFromHtml(bodyHtml)}</blockquote>`;
}

export function prependIfNotPresent(prependTo: string, prependString: string): string {
  // Only skip when the subject already carries the prefix as a whole token
  // ("Re:", "re[2]:", localized "RE : ") - "Reminder: ..." still gets "Re: "
  const pattern = new RegExp(`^\\s*${prependString}(\\[\\d+\\])?\\s*:`, "i");
  if (pattern.test(prependTo)) {
    return prependTo;
  }
  return `${prependString}: ${prependTo}`;
}

export interface DraftMessage {
  accountID: string;
  folderUids: { [_: string]: number };
}

export function isDraft(message: DraftMessage): boolean {
  return _.isNumber(message.folderUids.drafts);
}

export type ReplyWindowMode = "reply" | "reply-all" | "forward";

export function openReplyWindow(
  message: DraftMessage & { folderName: string; uid: number },
  mode: ReplyWindowMode,
) {
  // There's nobody to reply to on our own unsent draft: carry on writing it
  if (mode !== "forward" && isDraft(message)) {
    return openDraft(message);
  }

  return AppService.OpenSendWindow({
    mode,
    accountID: message.accountID,
    folderName: message.folderName,
    uid: message.uid,
  });
}

export function openDraft(message: DraftMessage) {
  return AppService.OpenSendWindow({
    mode: "draft",
    accountID: message.accountID,
    folderName: "drafts",
    uid: message.folderUids.drafts,
  });
}
