import _ from "lodash";
import React from "react";

import { AppService } from "../../bindings/github.com/oxygem/kanmail/internal/services/index.ts";
import keyboard, { ThreadComponent } from "../keyboard.ts";
import cheatsheetStore from "../stores/cheatsheet.ts";
import commandStore, { CommandOption, CommandPage } from "../stores/command.ts";
import mainEmailStore from "../stores/emails/main.ts";
import requestStore from "../stores/request.ts";
import searchStore from "../stores/search.ts";
import settingsStore from "../stores/settings.ts";
import { trackEvent } from "./analytics.ts";
import {
  buildAddColumnOptions,
  buildMoveFolderOptions,
  getMoveDataFromThreadComponent,
  moveOrCopyThread,
} from "./threads.ts";

// The reused thread handlers are written for React mouse/keyboard events and
// call stopPropagation unconditionally.
function fakeEvent() {
  return {
    stopPropagation: () => {},
    preventDefault: () => {},
    shiftKey: false,
  };
}

export function buildAddColumnPage(): CommandPage {
  return {
    header: "Add column...",
    options: buildAddColumnOptions(),
    creatable: true,
    placeholder: "Column name...",
    onSelect: (option) => {
      const value = (option.value || option.label || "").trim();
      settingsStore.addColumn(value);
    },
  };
}

function setAccountFilter(accountID: string | null) {
  settingsStore.setCurrentAccount(accountID);
  // The column date watermark depends on the account filter, rebuild threads
  mainEmailStore.processEmailChanges({ forceProcess: true });
  trackEvent("AccountFilter");
}

export function buildMovePage(component: ThreadComponent): CommandPage {
  const subject = component.props.thread[0].subject;
  const moveData = getMoveDataFromThreadComponent(component);

  return {
    header: (
      <span>
        Move <strong>{subject}</strong>...
      </span>
    ),
    options: buildMoveFolderOptions(component.props.columnId),
    creatable: true,
    onSelect: (option) => {
      moveOrCopyThread(moveData, option.value, keyboard.setMovingCurrentThread);
    },
  };
}

export function buildMoveSelectionPage(components: ThreadComponent[]): CommandPage {
  const columnId = keyboard.currentComponent?.props.columnId ?? components[0].props.columnId;

  return {
    header: (
      <span>
        Move <strong>{components.length} threads</strong>...
      </span>
    ),
    options: buildMoveFolderOptions(columnId),
    creatable: true,
    onSelect: (option) => keyboard.moveSelection(option.value),
  };
}

export function buildRootPage(): CommandPage {
  const component = keyboard.currentComponent;

  const actions = new Map<string, () => CommandPage | void>();
  const threadOptions: CommandOption[] = [];
  const appOptions: CommandOption[] = [];

  const addOption = (
    options: CommandOption[],
    value: string,
    label: string,
    action: () => CommandPage | void,
  ) => {
    options.push({ value, label });
    actions.set(value, action);
  };

  if (component) {
    const targets = keyboard.getActionTargets();
    const suffix = targets.length > 1 ? ` ${targets.length} threads` : "";

    addOption(threadOptions, "thread.archive", `Archive${suffix}`, () => {
      keyboard.archiveCurrentThread(fakeEvent());
    });
    // The welcome thread only exists locally, there's nowhere to move it to
    if (!component.isWelcome()) {
      addOption(threadOptions, "thread.move", `Move${suffix} to folder...`, () =>
        targets.length > 1 ? buildMoveSelectionPage(targets) : buildMovePage(component),
      );
    }
    addOption(threadOptions, "thread.trash", `Move${suffix} to trash`, () => {
      keyboard.trashCurrentThread(fakeEvent());
    });
    addOption(
      threadOptions,
      "thread.star",
      `${_.every(targets, (c) => c.isStarred()) ? "Unstar" : "Star"}${suffix}`,
      () => {
        keyboard.starCurrentThread(fakeEvent());
      },
    );
    addOption(threadOptions, "thread.reply", "Reply", () => {
      component.handleClickReply(fakeEvent());
    });
    addOption(threadOptions, "thread.replyAll", "Reply all", () => {
      component.handleClickReplyAll(fakeEvent());
    });
    addOption(threadOptions, "thread.forward", "Forward", () => {
      component.handleClickForward(fakeEvent());
    });
  }

  addOption(appOptions, "app.addColumn", "Add column...", () =>
    buildAddColumnPage(),
  );
  settingsStore.props.columnGroups
    .map((group, index) => ({ group, index }))
    .filter(({ index }) => index !== settingsStore.props.currentColumnGroupIndex)
    .forEach(({ group, index }) => {
      addOption(
        appOptions,
        `app.switchWorkflow.${index}`,
        `Switch workflow: ${group.name}`,
        () => {
          settingsStore.switchColumnGroup(index, "command");
        },
      );
    });
  if (settingsStore.props.currentAccount) {
    addOption(appOptions, "app.accountFilter.all", "Show all accounts", () => {
      setAccountFilter(null);
    });
  }
  settingsStore.props.accounts
    .filter((account) => account.id !== settingsStore.props.currentAccount)
    .forEach((account) => {
      addOption(
        appOptions,
        `app.accountFilter.${account.id}`,
        `Filter by account: ${account.name}`,
        () => {
          setAccountFilter(account.id);
        },
      );
    });
  addOption(appOptions, "app.compose", "Compose new email", () => {
    AppService.OpenSendWindow({});
  });
  addOption(appOptions, "app.search", "Search", () => {
    searchStore.focus();
  });
  addOption(appOptions, "app.undo", "Undo last action", () => {
    requestStore.undo();
  });
  addOption(appOptions, "app.settings", "Open settings", () => {
    AppService.OpenSettingsWindow("");
  });
  addOption(appOptions, "app.cheatsheet", "Show keyboard shortcuts", () => {
    cheatsheetStore.open();
  });

  const groups: { label: string; options: CommandOption[] }[] = [];
  if (threadOptions.length > 0) {
    groups.push({ label: "Thread", options: threadOptions });
  }
  groups.push({ label: "App", options: appOptions });

  const subject = component?.props.thread[0].subject;

  return {
    header: subject ? (
      <span>
        Commands for <strong>{subject}</strong>
      </span>
    ) : (
      "Commands"
    ),
    options: groups,
    placeholder: "Type a command...",
    onSelect: (option) => actions.get(option.value)?.(),
  };
}

export function openCommandBar() {
  commandStore.open(buildRootPage());
  trackEvent("OpenCommandBar");
}
