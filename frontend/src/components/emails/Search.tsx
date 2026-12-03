import React from "react";

import keyboard from "../../keyboard.ts";
import { subscribe } from "../../stores/base.tsx";
import cheatsheetStore from "../../stores/cheatsheet.ts";
import commandStore from "../../stores/command.ts";
import searchStore, { SearchSurface } from "../../stores/search.ts";
import settingsStore from "../../stores/settings.ts";
import QuickFind from "./QuickFind.tsx";

interface ISearchProps {
  query: string;
  surface: SearchSurface | null;
  threadOpen: boolean;
}

const getSearchScope = () =>
  [settingsStore.props.currentAccount, ...settingsStore.getCurrentColumns()].join("\n");

@subscribe([searchStore, ["query", "surface", "threadOpen"]], settingsStore)
export default class Search extends React.Component<ISearchProps> {
  input: HTMLInputElement | null = null;
  releaseKeyboard: (() => void) | null = null;
  scope = getSearchScope();

  componentDidMount() {
    searchStore.setField({
      focus: () => this.input?.focus(),
      blur: () => this.input?.blur(),
    });
    // Ahead of the app's shortcuts, which would otherwise have Enter archive
    // and the arrows walk the board behind the results
    window.addEventListener("keydown", this.handleWindowKeyDown, true);
  }

  componentDidUpdate() {
    const scope = getSearchScope();
    if (scope !== this.scope) {
      this.scope = scope;
      searchStore.refresh();
    }
  }

  componentWillUnmount() {
    searchStore.setField(null);
    window.removeEventListener("keydown", this.handleWindowKeyDown, true);
    this.releaseKeyboardIfHeld();
  }

  releaseKeyboardIfHeld() {
    if (this.releaseKeyboard) {
      this.releaseKeyboard();
      this.releaseKeyboard = null;
    }
  }

  handleFocus = () => {
    if (!this.releaseKeyboard) {
      this.releaseKeyboard = keyboard.suspend("Search");
    }
    searchStore.handleFieldFocus();
  };

  handleBlur = () => {
    this.releaseKeyboardIfHeld();
    searchStore.handleFieldBlur();
  };

  handleWindowKeyDown = (ev: KeyboardEvent) => {
    const inField = ev.target === this.input;
    const { surface, threadOpen } = this.props;

    if (ev.isComposing || commandStore.props.open || cheatsheetStore.props.open) {
      return;
    }
    // Out of the field there's only the Results page or a result's thread to
    // step through, and not from inside anything else that takes typing
    if (!inField && (keyboard.isSuspended() || (surface !== "results" && !threadOpen))) {
      return;
    }

    if (this.handleSearchKey(ev, inField)) {
      ev.preventDefault();
      ev.stopPropagation();
    }
  };

  handleSearchKey(ev: KeyboardEvent, inField: boolean): boolean {
    const { surface, threadOpen } = this.props;

    if (ev.key === "Escape") {
      const steppedBack = searchStore.stepBack();
      // With no search left the keys go back to the board
      if (!searchStore.props.surface) {
        this.input?.blur();
      }
      return steppedBack || inField;
    }

    if (ev.key === "Enter" && (ev.metaKey || ev.ctrlKey)) {
      if (inField) {
        searchStore.openResults();
      }
      return inField;
    }

    if (ev.altKey || ev.metaKey || ev.ctrlKey || ev.shiftKey) {
      return false;
    }

    // With a thread open the keys are its own, bar moving between the results
    // it sits beside
    if (threadOpen) {
      return surface === "results" && this.moveSelection(ev);
    }

    if (ev.key === "Enter") {
      if (ev.target instanceof HTMLButtonElement) {
        return false;
      }
      searchStore.searchNow();
      searchStore.openSelected();
      return true;
    }

    return surface !== null && this.moveSelection(ev);
  }

  moveSelection(ev: KeyboardEvent): boolean {
    if (ev.key !== "ArrowDown" && ev.key !== "ArrowUp") {
      return false;
    }
    searchStore.moveSelection(ev.key === "ArrowDown" ? 1 : -1);
    return true;
  }

  handleClear = () => {
    searchStore.clear();
    this.input?.blur();
  };

  render() {
    const { query, surface } = this.props;

    return (
      <div className="km-search-wrap">
        <div className={`km-search ${surface ? "open" : ""}`}>
          <i className="fa fa-search"></i>
          <input
            type="text"
            value={query}
            onChange={(ev) => searchStore.setQuery(ev.target.value)}
            onFocus={this.handleFocus}
            onBlur={this.handleBlur}
            placeholder="Search all mail"
            aria-label="Search all mail"
            autoComplete="off"
            autoCorrect="off"
            autoCapitalize="off"
            spellCheck="false"
            ref={(input) => {
              this.input = input;
            }}
          />
          {query && (
            <button
              type="button"
              className="btn-clear"
              aria-label="Clear search"
              onMouseDown={(ev) => ev.preventDefault()}
              onClick={this.handleClear}
            >
              <i className="fa fa-times"></i>
            </button>
          )}
        </div>
        {/* @ts-ignore */}
        <QuickFind />
      </div>
    );
  }
}
