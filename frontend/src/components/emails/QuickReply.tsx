import _ from "lodash";
import React from "react";

import {
  SendAttachment,
  SendOptions,
} from "../../../bindings/github.com/oxygem/kanmail/internal/emails/models.ts";
import {
  AppService,
  EmailsService,
} from "../../../bindings/github.com/oxygem/kanmail/internal/services/index.ts";
import { AccountSettings, Address, type Email } from "../../../bindings/github.com/oxygem/kanmail/internal/types/index.ts";
import keyboard, { metaKeyLabel } from "../../keyboard.ts";
import mainEmailStore from "../../stores/emails/main.ts";
import requestStore from "../../stores/request.ts";
import settingsStore from "../../stores/settings.ts";
import threadStore, { IThreadMessage } from "../../stores/thread.ts";
import { trackEvent } from "../../util/analytics.ts";
import { stopEventPropagation } from "../../util/element.ts";
import { restoreRemoteImages, safeDocumentFromHtml } from "../../util/html.ts";
import {
  AccountAddressOption,
  AddressOption,
  ReplyRecipients,
  addressKey,
  buildQuotedContent,
  buildReplyRecipients,
  getAccountContactOptions,
  hasReplyAllRecipients,
  isDraft,
  openDraft,
  prependIfNotPresent,
  toAddressOptions,
} from "../../util/send.ts";
import { formatAddress, joinNames } from "../../util/string.ts";
import Icon, { IconName } from "../Icon.tsx";
import PopoverMenu, { MenuItem } from "../PopoverMenu.tsx";
import Tooltip from "../Tooltip.tsx";
import ContactSelect from "../send/ContactSelect.tsx";
import EditorToolButtons from "../send/EditorToolButtons.tsx";
import SquireEditor, {
  SquireEditorApi,
  SquireFormatStates,
  buildComposeContent,
  defaultFormatStates,
} from "../send/SquireEditor.tsx";

export type Mode = "reply" | "reply-all" | "forward";

const MODES: { mode: Mode, label: string, icon: IconName }[] = [
  { mode: "reply", label: "Reply", icon: "reply" },
  { mode: "reply-all", label: "Reply all", icon: "reply-all" },
  { mode: "forward", label: "Forward", icon: "forward" },
];

interface IQuickReplyProps {
  latestMessage: IThreadMessage;
  // Whether there's more to the thread than drafts
  inConversation: boolean;
  fetching: boolean;
}

interface IQuickReplyState {
  expanded: boolean;
  mode: Mode;
  html: string;
  to: AddressOption[];
  cc: AddressOption[];
  bcc: AddressOption[];
  showCc: boolean;
  showBcc: boolean;
  recipientsEdited: boolean;
  fromIndex: number;
  attachments: SendAttachment[];
  forwardedAttachmentPaths: string[];
  // The message the composer was opened on, whatever arrives in the thread
  // while it's open - not least its own draft being saved
  source: IThreadMessage | null;
  // Opened on a saved draft to carry on with it, rather than as a new reply
  resuming: boolean;
  // The copy in the drafts folder, replaced by the next save and removed on send
  draft: Email | null;
  // What was last saved, to tell whether there are changes since
  savedContent: string | null;
  isLoadingDraft: boolean;
  isLoadingAttachments: boolean;
  isSending: boolean;
  isSaving: boolean;
  isSentOrSaved?: boolean;
  showFormatting: boolean;
  formatStates: SquireFormatStates;
}

// Everything a save stores, as one comparable value
function getDraftContent(state: IQuickReplyState): string {
  return JSON.stringify(_.pick(state, ["mode", "fromIndex", "to", "cc", "bcc", "html", "attachments"]));
}

export default class QuickReply extends React.Component<IQuickReplyProps, IQuickReplyState> {
  private releaseKeyboard: (() => void) | null = null;
  private editorApi: SquireEditorApi | null = null;

  constructor(props: IQuickReplyProps) {
    super(props);
    this.state = {
      expanded: false,
      mode: "reply",
      html: "",
      to: [],
      cc: [],
      bcc: [],
      showCc: false,
      showBcc: false,
      recipientsEdited: false,
      fromIndex: 0,
      attachments: [],
      forwardedAttachmentPaths: [],
      source: null,
      resuming: false,
      draft: null,
      savedContent: null,
      isLoadingDraft: false,
      isLoadingAttachments: false,
      isSending: false,
      isSaving: false,
      showFormatting: false,
      formatStates: defaultFormatStates,
    };
  }

  componentDidMount() {
    keyboard.quickReply = this;
  }

  componentDidUpdate(_prevProps: IQuickReplyProps, prevState: IQuickReplyState) {
    if (this.state.expanded && !prevState.expanded) {
      this.suspendKeyboard();
    } else if (!this.state.expanded && prevState.expanded) {
      this.resumeKeyboard();
    }
  }

  componentWillUnmount() {
    if (keyboard.quickReply === this) {
      keyboard.quickReply = null;
    }
    this.resumeKeyboard();
  }

  suspendKeyboard() {
    if (!this.releaseKeyboard) {
      this.releaseKeyboard = keyboard.suspend("QuickReply");
      document.addEventListener("keydown", this.handleKeyDown);
    }
  }

  resumeKeyboard() {
    if (this.releaseKeyboard) {
      this.releaseKeyboard();
      this.releaseKeyboard = null;
      document.removeEventListener("keydown", this.handleKeyDown);
    }
  }

  getSource(): IThreadMessage {
    return this.state.source || this.props.latestMessage;
  }

  getAccount(): AccountSettings | undefined {
    return _.find(
      settingsStore.props.accounts,
      a => a.id === this.getSource().accountID,
    );
  }

  getFromOptions(): AccountAddressOption[] {
    const account = this.getAccount();
    return account ? getAccountContactOptions(account) : [];
  }

  getFromAddress(): Address | null {
    const options = this.getFromOptions();
    return (options[this.state.fromIndex] || options[0])?.value[1] || null;
  }

  // The reply/forward body the editor is mounted with: an empty line to type
  // on, the account signature, then the quoted original
  getInitialEditorContent(message: IThreadMessage): string {
    return buildComposeContent(
      "<div><br></div>",
      this.getAccount()?.settings.signature || "",
      buildQuotedContent(message, message.body),
    );
  }

  getReplyRecipients(mode: Mode, message = this.getSource()): ReplyRecipients {
    return buildReplyRecipients(
      message,
      mode === "reply-all",
      this.getAccount(),
    );
  }

  canReplyAll(message = this.getSource()): boolean {
    return hasReplyAllRecipients(message, this.getAccount());
  }

  getDefaultMode(): Mode {
    return this.canReplyAll() ? "reply-all" : "reply";
  }

  getSubject(): string {
    if (this.state.resuming) {
      return this.state.draft!.subject;
    }
    return prependIfNotPresent(this.getSource().subject, this.state.mode === "forward" ? "Fwd" : "Re");
  }

  getRecipientState(
    mode: Mode,
    message = this.getSource(),
  ): Pick<IQuickReplyState, "to" | "cc" | "showCc" | "recipientsEdited"> {
    if (mode === "forward") {
      return { to: [], cc: [], showCc: false, recipientsEdited: false };
    }
    const { to, cc } = this.getReplyRecipients(mode, message);
    return {
      to: toAddressOptions(to),
      cc: toAddressOptions(cc),
      showCc: cc.length > 0,
      recipientsEdited: false,
    };
  }

  loadForwardedAttachments() {
    const source = this.getSource();
    if (!source.parts || source.parts.length === 0) {
      return;
    }

    this.setState({ isLoadingAttachments: true });

    EmailsService.CreateForwardAttachments(
      source.accountID,
      source.folderName,
      source.uid,
      source.parts,
    ).then(attachments => {
      if (this.state.expanded && this.state.mode === "forward") {
        // Concat, not replace: the user may have attached their own files
        // while the forwarded parts were downloading
        this.setState({
          attachments: _.concat(this.state.attachments, attachments),
          forwardedAttachmentPaths: _.map(attachments, attachment => attachment.path),
          isLoadingAttachments: false,
        });
      }
    }).catch(e => {
      this.setState({ isLoadingAttachments: false });
      requestStore.addError("Failed to load forwarded attachments", e);
    });
  }

  handleExpand = (mode?: Mode) => {
    const { latestMessage } = this.props;
    if (this.props.fetching || this.state.isLoadingDraft) {
      return;
    }

    // There's nobody to reply to on our own unsent draft: carry on writing it
    if (isDraft(latestMessage)) {
      this.resumeDraft(latestMessage);
      return;
    }

    const canReplyAll = this.canReplyAll(latestMessage);
    if (!mode) {
      mode = canReplyAll ? "reply-all" : "reply";
    } else if (mode === "reply-all" && !canReplyAll) {
      mode = "reply";
    }

    this.setState({
      expanded: true,
      mode,
      html: this.getInitialEditorContent(latestMessage),
      ...this.getRecipientState(mode, latestMessage),
      bcc: [],
      showBcc: false,
      fromIndex: 0,
      attachments: [],
      forwardedAttachmentPaths: [],
      source: latestMessage,
      resuming: false,
      draft: null,
      savedContent: null,
      isLoadingAttachments: false,
    }, () => {
      if (mode === "forward") {
        this.loadForwardedAttachments();
      }
    });
  };

  resumeDraft(message: IThreadMessage) {
    // A draft that isn't part of a conversation is a message in its own right,
    // with a subject line there's no room for here: that's for the full editor
    if (!this.props.inConversation) {
      openDraft(message).catch((e) => {
        requestStore.addError("Failed to open draft", e);
      });
      return;
    }

    this.setState({ isLoadingDraft: true });

    EmailsService.GetDraft(message.accountID, "drafts", message.folderUids.drafts).then((draft) => {
      const email = draft!.email!;
      const from = addressKey(email.from?.[0]);
      const fromIndex = _.findIndex(this.getFromOptions(), (option) => addressKey(option.value[1]) === from);
      const cc = toAddressOptions(email.cc || []);
      const bcc = toAddressOptions(email.bcc || []);

      this.setState({
        expanded: true,
        mode: "reply",
        // It comes back as it was written rather than cleaned for display, and
        // quotes somebody else's email, so its remote images are held back
        html: safeDocumentFromHtml(draft!.html),
        to: toAddressOptions(email.to || []),
        cc,
        bcc,
        showCc: cc.length > 0,
        showBcc: bcc.length > 0,
        fromIndex: Math.max(fromIndex, 0),
        attachments: draft!.attachments || [],
        forwardedAttachmentPaths: [],
        source: message,
        resuming: true,
        draft: email,
        savedContent: null,
        isLoadingDraft: false,
        isLoadingAttachments: false,
      });
    }).catch((e) => {
      this.setState({ isLoadingDraft: false });
      requestStore.addError("Failed to open draft", e);
    });
  }

  handleForward = () => {
    this.handleExpand("forward");
  };

  handleCancel = () => {
    this.setState({
      expanded: false,
      mode: "reply",
      html: "",
      to: [],
      cc: [],
      bcc: [],
      showCc: false,
      showBcc: false,
      attachments: [],
      forwardedAttachmentPaths: [],
      source: null,
      resuming: false,
      draft: null,
      savedContent: null,
      isLoadingAttachments: false,
      isSentOrSaved: undefined,
      showFormatting: false,
    });
  };

  handleSetMode = (mode: Mode) => {
    if (mode === this.state.mode) {
      return;
    }

    const attachments = _.filter(
      this.state.attachments,
      attachment => !_.includes(this.state.forwardedAttachmentPaths, attachment.path),
    );

    this.setState({
      mode,
      ...this.getRecipientState(mode),
      attachments,
      forwardedAttachmentPaths: [],
      isLoadingAttachments: false,
    }, () => {
      if (mode === "forward") {
        this.loadForwardedAttachments();
      }
    });
  };

  setRecipients(field: "to" | "cc" | "bcc", value: AddressOption[]) {
    this.setState({ [field]: value, recipientsEdited: true } as Pick<IQuickReplyState, typeof field | "recipientsEdited">);
  }

  handleKeyDown = (ev: KeyboardEvent) => {
    if (ev.key === "Escape") {
      // Skip if already handled, e.g. react-select closing its menu
      if (ev.defaultPrevented) {
        return;
      }
      // Cancelling resumes the global keyboard synchronously — stop the event
      // reaching its window listener, which would also close the thread.
      ev.stopPropagation();
      this.handleCancel();
    } else if (ev.key === "Enter" && (ev.metaKey || ev.ctrlKey)) {
      ev.preventDefault();
      ev.stopPropagation();
      this.handleSend();
    } else if (ev.key === "s" && (ev.metaKey || ev.ctrlKey)) {
      ev.preventDefault();
      ev.stopPropagation();
      this.handleSaveDraft();
    }
  };

  handleEditorReady = (api: SquireEditorApi) => {
    this.editorApi = api;

    // A draft being carried on with has nothing to save until it's changed.
    // Measured here as the editor normalizes the html it's given.
    if (this.state.resuming) {
      this.setState((state) => ({ savedContent: getDraftContent(state) }));
    }
  };

  handleEditorCommand = (command: string, value?: any) => {
    this.editorApi?.command(command, value);
  };

  handleClickAttach = () => {
    EmailsService.CreateSendAttachments().then(attachments => {
      this.setState({ attachments: _.concat(this.state.attachments, attachments) });
    }).catch(e => {
      requestStore.addError("Failed to attach files", e);
    });
  };

  // What's in the drafts folder opens in the full editor as that draft, once
  // anything changed since is saved too, so the two can't drift apart
  async popOutDraft() {
    const draft = this.hasUnsavedChanges() ? await this.saveDraft() : this.state.draft;
    if (!draft) {
      return;
    }

    try {
      await openDraft({ accountID: draft.accountID, folderUids: { drafts: draft.uid } });
      this.handleCancel();
    } catch (e) {
      requestStore.addError("Failed to open send window", e);
    }
  }

  handlePopOut = () => {
    if (this.state.draft?.uid) {
      this.popOutDraft();
      return;
    }

    const source = this.getSource();
    const emails = (options: AddressOption[]) => _.map(options, option => option.value.email);
    const carryRecipients = this.state.mode === "forward" || this.state.recipientsEdited;

    AppService.OpenSendWindow({
      mode: this.state.mode,
      accountID: source.accountID,
      folderName: source.folderName,
      uid: source.uid,
      subject: this.getSubject(),
      body: this.state.html,
      to: carryRecipients ? emails(this.state.to) : [],
      cc: carryRecipients ? emails(this.state.cc) : [],
      bcc: emails(this.state.bcc),
      // While forwarded parts are still downloading pass nothing, letting the
      // full editor re-collect them itself
      attachments: this.state.isLoadingAttachments
        ? undefined
        : this.state.attachments,
    }).then(() => {
      // Only discard the quick reply once the send window actually opened -
      // wiping it first would lose the typed reply if the open fails
      this.handleCancel();
    }).catch((e) => {
      requestStore.addError("Failed to open send window", e);
    });
  };

  isBusy(): boolean {
    return this.state.isSending || this.state.isSaving || this.state.isLoadingAttachments;
  }

  canSend(): boolean {
    return !this.isBusy() && this.state.to.length > 0;
  }

  hasUnsavedChanges(): boolean {
    return this.state.savedContent !== getDraftContent(this.state);
  }

  getSendOptions(from: Address): SendOptions {
    const source = this.getSource();
    const addresses = (options: AddressOption[]) => _.map(options, option => option.value);

    return {
      subject: this.getSubject(),
      html: restoreRemoteImages(this.state.html),
      text: "",
      from,
      to: addresses(this.state.to),
      cc: addresses(this.state.cc),
      bcc: addresses(this.state.bcc),
      attachments: this.state.attachments,
      // A draft being carried on with already says what it replies to. For a
      // new reply, the store prefixes references with the account to thread
      // by, where the headers we send want them as the server gave them.
      replyingTo: this.state.resuming
        ? undefined
        : { ...source, references: source.originalReferences },
      draft: this.state.draft,
    };
  }

  getFromAddressOrError(): Address | null {
    const from = this.getFromAddress();
    if (!from) {
      requestStore.addError(
        "Quick reply",
        new Error(`No account found for ${this.getSource().accountID}`),
      );
    }
    return from;
  }

  async saveDraft(): Promise<Email | null> {
    const from = this.getFromAddressOrError();
    if (!from) {
      return null;
    }

    this.setState({ isSaving: true });

    const savedContent = getDraftContent(this.state);

    try {
      const draft = await EmailsService.SaveDraft(this.getSource().accountID, this.getSendOptions(from));
      trackEvent("SaveDraft");
      this.setState({ isSaving: false, draft, savedContent });
      return draft;
    } catch (e) {
      this.setState({ isSaving: false });
      requestStore.addError("Failed to save draft", e);
      return null;
    }
  }

  handleSaveDraft = () => {
    if (!this.isBusy()) {
      this.saveDraft();
    }
  };

  handleSend = () => {
    if (!this.canSend()) {
      return;
    }

    const from = this.getFromAddressOrError();
    if (!from) {
      return;
    }

    this.setState({ isSending: true, isSentOrSaved: undefined });

    const sentBodyHtml = this.state.html;
    const { draft } = this.state;

    EmailsService.SendEmail(this.getSource().accountID, this.getSendOptions(from)).then(sentEmail => {
      trackEvent("QuickReply");
      this.handleCancel();
      this.setState({ isSending: false, isSentOrSaved: true });

      // The draft went with the send: take it out now rather than have it sit
      // next to the sent message until the drafts folder syncs
      if (draft?.uid) {
        mainEmailStore.deleteEmailsFromAccountFolder(draft.accountID, "drafts", [draft.uid]);
      }

      if (sentEmail) {
        const newThread = mainEmailStore.injectSentEmail(sentEmail);
        if (newThread) {
          const knownBodies = new Map<string, string>([
            [`${sentEmail.accountID}-${sentEmail.messageId}`, sentBodyHtml],
          ]);
          threadStore.replaceCurrentThread(newThread, knownBodies);
        } else {
          threadStore.reloadThread();
        }
        // The backend emits a sent folder sync, which reconciles the injected
        // email with the real server-side message.
      } else {
        threadStore.reloadThread();
      }
    }).catch(e => {
      this.setState({ isSending: false, isSentOrSaved: false });
      requestStore.addError("Failed to send quick reply", e);
    });
  };

  getPlaceholder(mode: Mode): string {
    const { to, cc } = this.getReplyRecipients(mode);
    const names = _.uniq(_.map(_.concat(to, cc), address => formatAddress(address, true)));
    const label = mode === "reply-all" ? "Reply all" : "Reply";
    return names.length > 0 ? `${label} to ${joinNames(names)}…` : `${label}…`;
  }

  renderDraftDock() {
    return (
      <div className="reply-dock" onClick={stopEventPropagation}>
        <Tooltip position="top" text={<span>Edit draft (<i className="fa fa-keyboard-o" /> r)</span>}>
          <button type="button" className="reply-field" onClick={() => this.handleExpand()}>
            {this.state.isLoadingDraft
              ? <Icon name="loader" className="spin" />
              : <Icon name="pencil" />}
            <span>Continue writing this draft…</span>
          </button>
        </Tooltip>
      </div>
    );
  }

  renderCollapsed() {
    if (isDraft(this.props.latestMessage)) {
      return this.renderDraftDock();
    }

    const mode = this.getDefaultMode();
    const shortcut = mode === "reply-all" ? "a" : "r";

    return (
      <div className="reply-dock" onClick={stopEventPropagation}>
        <Tooltip position="top" text={<span>{mode === "reply-all" ? "Reply all" : "Reply"} (<i className="fa fa-keyboard-o" /> {shortcut})</span>}>
          <button
            type="button"
            className="reply-field"
            onClick={() => this.handleExpand(mode)}
          >
            <Icon name={mode} />
            <span>{this.getPlaceholder(mode)}</span>
          </button>
        </Tooltip>
        <Tooltip position="top" text={<span>Forward (<i className="fa fa-keyboard-o" /> f)</span>}>
          <button
            type="button"
            className="forward-btn"
            onClick={this.handleForward}
          >
            <Icon name="forward" />
            Forward
          </button>
        </Tooltip>
      </div>
    );
  }

  renderModeMenu() {
    const current = _.find(MODES, { mode: this.state.mode })!;
    const modes = _.filter(MODES, ({ mode }) => mode !== "reply-all" || this.canReplyAll());

    return (
      <PopoverMenu
        triggerClassName="mode-btn"
        align="left"
        trigger={<>
          <Icon name={current.icon} size={16} />
          {current.label}
          <Icon name="chevron-down" size={14} className="chevron" />
        </>}
      >
        {(close) => _.map(modes, ({ mode, label, icon }) => (
          <MenuItem
            key={mode}
            icon={icon}
            label={label}
            active={mode === this.state.mode}
            close={close}
            onClick={() => this.handleSetMode(mode)}
          />
        ))}
      </PopoverMenu>
    );
  }

  renderRecipientRow(field: "cc" | "bcc", label: string) {
    return (
      <div className="composer-row">
        <span className="label">{label}</span>
        <div className="recip">
          <ContactSelect
            id={`quick-reply-${field}`}
            compact
            value={this.state[field]}
            onChange={(value) => this.setRecipients(field, value)}
          />
        </div>
      </div>
    );
  }

  renderRecipients() {
    return (
      <>
        <div className="composer-row composer-top">
          {this.state.resuming
            ? <span className="mode-label"><Icon name="pencil" size={16} />Draft</span>
            : this.renderModeMenu()}
          <span className="label">to</span>
          <div className="recip">
            <ContactSelect
              id="quick-reply-to"
              compact
              value={this.state.to}
              onChange={(to) => this.setRecipients("to", to)}
            />
          </div>
          {!this.state.showCc && (
            <button type="button" className="text-btn" onClick={() => this.setState({ showCc: true })}>Cc</button>
          )}
          {!this.state.showBcc && (
            <button type="button" className="text-btn" onClick={() => this.setState({ showBcc: true })}>Bcc</button>
          )}
        </div>
        {this.state.showCc && this.renderRecipientRow("cc", "cc")}
        {this.state.showBcc && this.renderRecipientRow("bcc", "bcc")}
      </>
    );
  }

  renderAttachments() {
    if (!this.state.isLoadingAttachments && this.state.attachments.length === 0) {
      return null;
    }

    return (
      <div className="composer-attachments">
        {this.state.isLoadingAttachments && (
          <div className="attachment loading">
            <Icon name="loader" size={14} className="spin" />
            <span>Loading attachments&hellip;</span>
          </div>
        )}
        {_.map(this.state.attachments, (attachment, i) => (
          <div
            key={attachment.path}
            className="attachment"
            title="Remove attachment"
            onClick={() => {
              const attachments = [...this.state.attachments];
              attachments.splice(i, 1);
              this.setState({ attachments });
            }}
          >
            <Icon name="paperclip" size={14} />
            <span>{attachment.filename}</span>
          </div>
        ))}
      </div>
    );
  }

  renderFrom() {
    const options = this.getFromOptions();
    const from = this.getFromAddress();
    if (!from) {
      return null;
    }

    const color = settingsStore.getAccountAccentColor(this.getSource().accountID) || "var(--faint)";
    const label = <><i className="dot" style={{ background: color }} />{from.email}</>;

    if (options.length < 2) {
      return <span className="from">{label}</span>;
    }

    return (
      <PopoverMenu triggerClassName="from" placement="above" trigger={label}>
        {(close) => _.map(options, (option, i) => (
          <MenuItem
            key={option.label}
            label={option.label}
            active={i === this.state.fromIndex}
            close={close}
            onClick={() => this.setState({ fromIndex: i })}
          />
        ))}
      </PopoverMenu>
    );
  }

  renderSaveButton() {
    let icon: IconName = "save";
    let text = <span>Save draft (<i className="fa fa-keyboard-o" /> {metaKeyLabel}+s)</span>;

    if (this.state.isSaving) {
      icon = "loader";
    } else if (this.state.draft && !this.hasUnsavedChanges()) {
      icon = "check";
      text = <span>Saved to drafts</span>;
    }

    return (
      <Tooltip position="top" text={text}>
        <button
          type="button"
          className="tool-btn"
          onClick={this.handleSaveDraft}
          disabled={this.state.isSending || this.state.isSaving}
        >
          <Icon name={icon} className={this.state.isSaving ? "spin" : undefined} />
        </button>
      </Tooltip>
    );
  }

  renderDiscardButton() {
    const hasDraft = Boolean(this.state.draft);

    return (
      <Tooltip
        position="top"
        text={hasDraft
          ? <span>Close, keeping the draft as last saved (<i className="fa fa-keyboard-o" /> esc)</span>
          : <span>Discard (<i className="fa fa-keyboard-o" /> esc)</span>}
      >
        <button
          type="button"
          className={hasDraft ? "tool-btn" : "tool-btn discard"}
          onClick={this.handleCancel}
          disabled={this.state.isSending}
        >
          <Icon name={hasDraft ? "x" : "trash"} />
        </button>
      </Tooltip>
    );
  }

  renderSendButtonContent() {
    if (this.state.isSending) {
      return <>Sending <Icon name="loader" size={16} className="spin" /></>;
    }
    if (this.state.isSentOrSaved === false) {
      return <>Retry <Icon name="send" size={16} /></>;
    }
    return <>Send <Icon name="send" size={16} /></>;
  }

  renderExpanded() {
    const sendClasses = ["send-btn"];
    if (this.state.isSentOrSaved === false) {
      sendClasses.push("error");
    }

    return (
      <div className="composer" onClick={stopEventPropagation}>
        {this.renderRecipients()}

        <SquireEditor
          key={this.state.mode === "forward" ? "forward" : "reply"}
          initialContent={this.state.html}
          autoFocus
          onReady={this.handleEditorReady}
          onFormatStateChange={(states) => this.setState({ formatStates: states })}
          onUpdate={(data) => this.setState({ html: data })}
        />

        {this.renderAttachments()}

        {this.state.showFormatting && (
          <div className="composer-formatting">
            <EditorToolButtons
              formatStates={this.state.formatStates}
              onCommand={this.handleEditorCommand}
            />
          </div>
        )}

        <div className="composer-actions">
          <button type="button" className="tool-btn" title="Attach files" onClick={this.handleClickAttach}>
            <Icon name="paperclip" />
          </button>
          <button
            type="button"
            className={`tool-btn${this.state.showFormatting ? " active" : ""}`}
            title="Formatting"
            onClick={() => this.setState({ showFormatting: !this.state.showFormatting })}
          >
            <Icon name="type" />
          </button>
          <PopoverMenu
            triggerClassName="tool-btn"
            title="More"
            align="left"
            placement="above"
            trigger={<Icon name="more" />}
          >
            {(close) => (
              <MenuItem icon="external-link" label="Open in full editor" close={close} onClick={this.handlePopOut} />
            )}
          </PopoverMenu>
          <span className="spacer" />
          {this.renderFrom()}
          {this.renderSaveButton()}
          {this.renderDiscardButton()}
          <Tooltip
            position="top"
            text={<span>Send (<i className="fa fa-keyboard-o" /> {metaKeyLabel}+enter)</span>}
          >
            <button
              type="button"
              className={sendClasses.join(" ")}
              onClick={this.handleSend}
              disabled={!this.canSend()}
            >
              {this.renderSendButtonContent()}
            </button>
          </Tooltip>
        </div>
      </div>
    );
  }

  render() {
    if (this.state.expanded) {
      return this.renderExpanded();
    }
    // Hidden while the thread loads, but still mounted: a composer left open
    // has to outlive the thread reloading under it
    return this.props.fetching ? null : this.renderCollapsed();
  }
}
