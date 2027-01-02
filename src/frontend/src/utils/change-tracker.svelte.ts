const ARRAY_MUTATORS = new Set(["push", "pop", "shift", "unshift", "splice", "sort", "reverse"]);

const isObject = (value: unknown): boolean => typeof value === "object" && value !== null;

function differs(current: any, saved: any) {
  if (Array.isArray(saved)) {
    return current.length !== saved.length || saved.some((item, i) => item !== current[i]);
  }
  return Object.keys({ ...saved, ...current }).some((key) => current[key] !== saved[key]);
}

/**
 * An editable list that knows whether it differs from its saved version.
 *
 * `data` is a proxy over Svelte's own state proxy. It compares only the object
 * or array that an edit touches, as a list may have 100 000 rules. Objects are
 * identified by reference: rule IDs are unique only within their parent.
 */
export class ChangeTracker<T extends object> {
  readonly data: T[];

  /** A shallow copy of each saved object and array, by its state proxy. */
  #saved = new WeakMap<object, any>();
  #dirty = new Set<object>();
  #version = $state(0);
  #rulesVersion = $state(0);

  #proxies = new WeakMap<object, any>();
  #targets = new WeakMap<object, object>();

  constructor(items: T[]) {
    const state = $state(items);
    this.#save(state, items);
    this.data = this.#wrap(state);
  }

  /**
   * Changes with every edit that may concern rules, also when items are added,
   * moved or removed, but not with other fields of an item like its name. Read
   * it to depend on all rules.
   */
  get rulesVersion() {
    return this.#rulesVersion;
  }

  get isDirty() {
    void this.#version;
    return this.#dirty.size > 0;
  }

  /** The items as they were saved last. Their nested lists have the current rows. */
  get savedItems(): readonly Readonly<T>[] {
    void this.#version;
    return this.#saved.get(this.#unwrap(this.data)).map((item: object) => this.#saved.get(item));
  }

  hasChangesIn(items: object[]) {
    const array = this.#unwrap(items);
    if (this.#dirty.has(array)) return true;
    return this.#dirty.size > 0 && array.some((item: object) => this.#dirty.has(item));
  }

  /** Takes over fields that the server has stored already. Other edits stay unsaved. */
  acknowledgeUpdate(item: T, fields: Partial<T>) {
    const target = this.#unwrap(item);
    const saved = this.#saved.get(target);
    for (const [field, value] of Object.entries(fields)) {
      this.#forget(target[field]);
      target[field] = value;
      saved[field] = this.#save(target[field], value);
    }
    this.#check(target);
  }

  /** Appends an item that the server has stored already. */
  acknowledgeNewItem(item: T) {
    const list = this.#unwrap(this.data);
    list.push(item);
    this.#saved.get(list).push(this.#save(list.at(-1), item));
    this.#check(list);
  }

  /** Records `value`, which `state` wraps. Reading `state` would create a signal per field. */
  #save(state: any, value: any) {
    if (!isObject(value)) return value;
    const saved = Array.isArray(value) ? [...value] : { ...value };
    for (const key in saved) {
      if (isObject(saved[key])) saved[key] = this.#save(state[key], saved[key]);
    }
    this.#saved.set(state, saved);
    return state;
  }

  /** Replaced rows must not keep the list unsaved. */
  #forget(state: any) {
    const saved = this.#saved.get(state);
    if (!saved) return;
    this.#saved.delete(state);
    this.#dirty.delete(state);
    for (const key in saved) this.#forget(saved[key]);
  }

  #check(target: any, field?: PropertyKey) {
    // An object without a saved version is new, which its array shows.
    const saved = this.#saved.get(target);
    if (saved && differs(target, saved)) this.#dirty.add(target);
    else this.#dirty.delete(target);
    this.#version += 1;
    if (field === undefined || field === "rules" || !("rules" in target)) this.#rulesVersion += 1;
  }

  #unwrap(value: any): any {
    return this.#targets.get(value) ?? value;
  }

  #wrap(target: any): any {
    if (!isObject(target)) return target;
    const known = this.#proxies.get(target);
    if (known) return known;

    const isArray = Array.isArray(target);
    const proxy = new Proxy(target, {
      get: (_, key) => {
        if (isArray && ARRAY_MUTATORS.has(key as string)) {
          // Compares once, not after every element that the method moves.
          return (...args: any[]) => {
            const result = (target as any)[key](...args.map((arg) => this.#unwrap(arg)));
            this.#check(target);
            // Removed objects may be edited and inserted again.
            return this.#wrap(result);
          };
        }
        return this.#wrap(target[key]);
      },
      set: (_, key, value) => {
        target[key] = this.#unwrap(value);
        this.#check(target, key);
        return true;
      },
      deleteProperty: (_, key) => {
        delete target[key];
        this.#check(target, key);
        return true;
      },
    });
    this.#proxies.set(target, proxy);
    this.#targets.set(proxy, target);
    return proxy;
  }
}
