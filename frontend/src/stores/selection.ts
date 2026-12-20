import _ from "lodash";

import type { ThreadComponent } from "../keyboard.ts";

export interface SelectableThreadComponent extends ThreadComponent {
  setSelected: (selected: boolean) => void;
}

function getKey(component: ThreadComponent): string {
  return `${component.props.columnId}:${component.props.thread.hash}`;
}

// Search results can't be selected, nor can the welcome thread or one mid-action
function isSelectable(component: ThreadComponent): component is SelectableThreadComponent {
  return "setSelected" in component && !component.isWelcome() && !component.isBusy();
}

// Selected threads, keyed by column and thread hash so a thread stays selected
// when its column re-renders and remounts the component
class SelectionStore {
  private components = new Map<string, SelectableThreadComponent>();

  has = (component: ThreadComponent): boolean =>
    this.components.has(getKey(component));

  get size(): number {
    return this.getComponents().length;
  }

  add = (component: ThreadComponent) => {
    if (!isSelectable(component)) {
      return;
    }
    this.components.set(getKey(component), component);
    component.setSelected(true);
  };

  remove = (component: ThreadComponent) => {
    const key = getKey(component);
    this.components.get(key)?.setSelected(false);
    this.components.delete(key);
  };

  toggle = (component: ThreadComponent) => {
    if (this.has(component)) {
      this.remove(component);
    } else {
      this.add(component);
    }
  };

  // Called on mount: a remounted component replaces its old instance
  replace = (component: SelectableThreadComponent) => {
    const key = getKey(component);
    if (this.components.has(key)) {
      this.components.set(key, component);
    }
  };

  getComponents = (): SelectableThreadComponent[] =>
    _.filter(
      Array.from(this.components.values()),
      (component) => Boolean(component.element) && !component.isBusy(),
    );

  clear = () => {
    const components = Array.from(this.components.values());
    this.components.clear();
    _.each(components, (component) => component.setSelected(false));
  };
}

const selectionStore = new SelectionStore();
export default selectionStore;
