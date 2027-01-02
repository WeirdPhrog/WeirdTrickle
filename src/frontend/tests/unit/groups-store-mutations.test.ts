import assert from "node:assert";
import { describe, it } from "node:test";

import { installSvelteRunesMocks } from "../mocks/setup-svelte-runes";

installSvelteRunesMocks();

type Rule = {
  id: string;
  enable: boolean;
  name: string;
  rule: string;
  type: string;
};

type Group = {
  id: string;
  name: string;
  color: string;
  interface: string;
  enable: boolean;
  rules: Rule[];
};

const createMemoryStorage = () => {
  const store = new Map<string, string>();

  return {
    getItem(key: string) {
      return store.has(key) ? store.get(key)! : null;
    },
    setItem(key: string, value: string) {
      store.set(key, String(value));
    },
    removeItem(key: string) {
      store.delete(key);
    },
    clear() {
      store.clear();
    },
    key(index: number) {
      return Array.from(store.keys())[index] ?? null;
    },
    get length() {
      return store.size;
    },
  };
};

const patchGlobal = (key: string, value: unknown) => {
  const original = Object.getOwnPropertyDescriptor(globalThis, key);
  Object.defineProperty(globalThis, key, {
    value,
    configurable: true,
    writable: true,
  });

  return () => {
    if (original) {
      Object.defineProperty(globalThis, key, original);
      return;
    }
    delete (globalThis as any)[key];
  };
};

const restoreLocalStorage = patchGlobal("localStorage", createMemoryStorage());
type ProcessLike = { env?: unknown };
const processObj = (globalThis as unknown as { process?: ProcessLike }).process;
const originalProcessEnvDescriptor = processObj
  ? Object.getOwnPropertyDescriptor(processObj, "env")
  : undefined;
if (processObj) {
  Object.defineProperty(processObj, "env", {
    value: { NODE_ENV: "test" },
    configurable: true,
    writable: true,
  });
}
const { GroupsStore } = await import("../../src/modules/groups/groups.svelte");
if (processObj) {
  if (originalProcessEnvDescriptor) {
    Object.defineProperty(processObj, "env", originalProcessEnvDescriptor);
  } else {
    delete processObj.env;
  }
}
restoreLocalStorage();

const makeRule = (id: string, name = id, pattern = `${id}.example.com`): Rule => ({
  id,
  enable: true,
  name,
  rule: pattern,
  type: "domain",
});

const makeGroup = (id: string, rules: Rule[] = []): Group => ({
  id,
  name: `group-${id}`,
  color: "#ffffff",
  interface: "all",
  enable: true,
  rules,
});

const createStore = (groups: Group[] = []) => {
  const store = new GroupsStore();
  store.data.splice(0, store.data.length, ...structuredClone(groups));
  store.open_state = {};
  for (const group of store.data) {
    store.open_state[group.id] = false;
  }
  return store;
};

const groupIds = (store: InstanceType<typeof GroupsStore>) => store.data.map((group) => group.id);
const ruleIds = (store: InstanceType<typeof GroupsStore>, groupIndex: number) =>
  store.data[groupIndex]?.rules.map((rule) => rule.id) ?? [];

const withPatchedGlobal = async <T>(key: string, value: unknown, action: () => T | Promise<T>) => {
  const restore = patchGlobal(key, value);
  try {
    return await action();
  } finally {
    restore();
  }
};

describe("GroupsStore mutations and validation", () => {
  it("finds case-insensitive duplicates within each domain rule type without changing text", () => {
    const kinds = ["domain", "namespace", "wildcard"];
    const rules = kinds.map((type, i) => ({
      ...makeRule(String(i), type, "MiXeD.example"),
      type,
    }));
    const store = createStore([makeGroup("first", rules)]);
    store.refreshDuplicates();
    assert.strictEqual(store.hasDuplicates("first"), false);
    store.data.push(
      makeGroup(
        "second",
        rules.map((r) => ({ ...r, rule: "mixed.EXAMPLE" })),
      ),
    );
    store.refreshDuplicates();
    for (const rule of store.data[0].rules) {
      assert.strictEqual(store.isRuleDuplicate("first", rule.id), true);
      assert.strictEqual(store.isRuleDuplicate("second", rule.id), true);
      assert.strictEqual(rule.rule, "MiXeD.example");
    }
  });

  it("validates stored rules even without rendered inputs and ignores unrelated DOM errors", async () => {
    const store = createStore([makeGroup("g1", [makeRule("r1", "invalid", "")])]);

    await withPatchedGlobal("document", { querySelector: () => null }, () => {
      store.checkRulesValidityState();
      assert.strictEqual(store.firstInvalidRule.size > 0, true);
    });

    store.data[0].rules[0].rule = "valid.example.com";
    await withPatchedGlobal("document", { querySelector: () => ({}) }, () => {
      store.checkRulesValidityState();
      assert.strictEqual(store.firstInvalidRule.size > 0, false);
    });
  });

  it("addGroup prepends group, adds default rule and opens it", async () => {
    const store = createStore([makeGroup("g1", [makeRule("r1")])]);

    await withPatchedGlobal("document", { querySelector: () => null }, async () => {
      await store.addGroup();
    });

    assert.strictEqual(store.data.length, 2);
    assert.strictEqual(store.data[0].rules.length, 1);
    assert.strictEqual(store.open_state[store.data[0].id], true);
    assert.deepStrictEqual(groupIds(store).slice(1), ["g1"]);
  });

  it("deleteItems respects confirm and removes open_state entry", async () => {
    const store = createStore([makeGroup("g1"), makeGroup("g2")]);
    store.open_state.g1 = true;
    store.open_state.g2 = true;

    await withPatchedGlobal(
      "confirm",
      () => false,
      () => {
        store.deleteItems(["g1"]);
        assert.deepStrictEqual(groupIds(store), ["g1", "g2"]);
      },
    );

    await withPatchedGlobal(
      "confirm",
      () => true,
      () => {
        store.deleteItems(["g1"]);
        assert.deepStrictEqual(groupIds(store), ["g2"]);
        assert.strictEqual("g1" in store.open_state, false);
      },
    );
  });

  it("deleteItems removes several groups and asks once", async () => {
    const store = createStore(["g1", "g2", "g3", "g4"].map((id) => makeGroup(id)));
    for (const id of groupIds(store)) store.open_state[id] = true;
    for (const id of ["g1", "g3", "g4"]) store.toggleSelection(id);
    const questions: string[] = [];
    const confirm = (question: string) => Boolean(questions.push(question));
    await withPatchedGlobal("confirm", confirm, () => store.deleteItems(["g4", "g1"]));
    assert.deepStrictEqual(groupIds(store), ["g2", "g3"]);
    assert.deepStrictEqual(Object.keys(store.open_state), ["g2", "g3"]);
    assert.strictEqual(questions.length, 1);
    assert.match(questions[0], /\(2\)/);
    // A later item with the ID of a deleted one is not selected.
    assert.deepStrictEqual([...store.selectedIds], ["g3"]);
  });

  it("searches once after an edit, however many groups or rules it concerns", async () => {
    const rules = ["a", "b", "c"].map((id) => makeRule(id));
    const groups = () => ["g1", "g2", "g3", "g4"].map((id) => makeGroup(id, rules));
    const added = () => [makeGroup("g5"), makeGroup("g6")];
    type Store = ReturnType<typeof createStore>;
    const edits: [string, (store: Store) => unknown][] = [
      ["deleteItems", (store) => store.deleteItems(["g4", "g1", "g2"])],
      ["addGroups", (store) => store.addGroups(added())],
      ["overwriteGroups", (store) => store.overwriteGroups(added())],
      ["addRulesToGroup", (store) => store.addRulesToGroup(0, [makeRule("d"), makeRule("e")])],
      ["addRuleToGroup", (store) => store.addRuleToGroup(0, makeRule("d"))],
      ["deleteRuleFromGroup", (store) => store.deleteRuleFromGroup(0, 1)],
      ["changeRuleIndex", (store) => store.changeRuleIndex(0, 0, 1, 2)],
      ["changeIndex", (store) => store.changeIndex(0, 2)],
      ["sortGroupRules", (store) => store.sortGroupRules(0, "name", "desc")],
      ["restoreGroupRulesOrder", (store) => store.restoreGroupRulesOrder(0, ["c", "b", "a"])],
    ];
    for (const [name, edit] of edits) {
      const store = createStore(groups());
      // Each search reads all rules. One for each group would take seconds.
      const sizes: number[] = [];
      store.performSearch = () => void sizes.push(store.data.length);
      await withPatchedGlobal(
        "confirm",
        () => true,
        () => edit(store),
      );
      assert.deepStrictEqual(sizes, [store.data.length], name);
    }
  });

  it("changeIndex supports before/after and clamps target indexes", () => {
    const store = createStore([makeGroup("a"), makeGroup("b"), makeGroup("c")]);

    store.changeIndex(0, 2, "before");
    assert.deepStrictEqual(groupIds(store), ["b", "a", "c"]);

    store.changeIndex(0, 99, "after");
    assert.deepStrictEqual(groupIds(store), ["a", "c", "b"]);

    store.changeIndex(0, 0, "before");
    assert.deepStrictEqual(groupIds(store), ["a", "c", "b"]);
  });

  it("dropping a group into a slot reorders the groups", () => {
    const store = createStore([makeGroup("a"), makeGroup("b"), makeGroup("c")]);

    store.dropItem({ index: 0 }, { index: 2, insert: "before" });

    assert.deepStrictEqual(groupIds(store), ["b", "a", "c"]);
  });

  it("omits a blank new row from the detached export, but keeps existing and named rows", async () => {
    const store = createStore([makeGroup("g1", [makeRule("r1")])]);

    await store.addRuleToGroup(0, { ...makeRule("r2", "", ""), type: "namespace" }, false);
    assert.deepStrictEqual(ruleIds(store, 0), ["r2", "r1"]);
    store.checkRulesValidityState();
    assert.strictEqual(store.firstInvalidRule.size > 0, false);
    assert.deepStrictEqual(
      store.toConfigPayload().groups[0].rules.map((r) => r.id),
      ["r1"],
    );
    store.data[0].rules[0].name = "keep";
    store.data[0].rules[1].rule = "";
    store.checkRulesValidityState();
    assert.strictEqual(store.firstInvalidRule.size > 0, true);
    assert.strictEqual(store.toConfigPayload().groups[0].rules.length, 2);

    await store.addRuleToGroup(99, makeRule("r3"), false);
    assert.deepStrictEqual(ruleIds(store, 0), ["r2", "r1"]);
  });

  it("deleteRuleFromGroup removes by index and keeps out-of-range behavior", () => {
    const store = createStore([makeGroup("g1", [makeRule("r1"), makeRule("r2"), makeRule("r3")])]);

    store.deleteRuleFromGroup(0, 1);
    assert.deepStrictEqual(ruleIds(store, 0), ["r1", "r3"]);

    store.deleteRuleFromGroup(0, 99);
    assert.deepStrictEqual(ruleIds(store, 0), ["r1", "r3"]);
  });

  it("changeRuleIndex reorders rules inside and across groups", () => {
    const store = createStore([
      makeGroup("g1", [makeRule("a"), makeRule("b"), makeRule("c")]),
      makeGroup("g2", [makeRule("d")]),
    ]);

    store.changeRuleIndex(0, 0, 0, 2, "c", "before");
    assert.deepStrictEqual(ruleIds(store, 0), ["b", "a", "c"]);

    store.changeRuleIndex(0, 0, 1, 0, "d", "after");
    assert.deepStrictEqual(ruleIds(store, 0), ["a", "c"]);
    assert.deepStrictEqual(ruleIds(store, 1), ["d", "b"]);
  });

  it("moving a same-ID rule into another group keeps both rules with unique IDs", () => {
    const store = createStore([
      makeGroup("g1", [makeRule("abcdef12", "Moving")]),
      makeGroup("g2", [makeRule("abcdef12", "Existing")]),
    ]);
    store.changeRuleIndex(0, 0, 1, 0, "abcdef12", "before");
    assert.strictEqual(store.data[0].rules.length, 0);
    const rules = store.data[1].rules;
    assert.deepStrictEqual(
      rules.map((rule) => rule.name),
      ["Moving", "Existing"],
    );
    assert.strictEqual(rules[1].id, "abcdef12");
    assert.notStrictEqual(rules[0].id, rules[1].id);
    assert.match(rules[0].id, /^[0-9a-f]{8}$/);
  });

  it("sortGroupRules and restoreGroupRulesOrder update order with return flags", () => {
    const store = createStore([makeGroup("g1", [makeRule("r1", "beta"), makeRule("r2", "alpha")])]);
    const initial = ruleIds(store, 0);

    const sorted = store.sortGroupRules(0, "name", "asc");
    assert.strictEqual(sorted, true);
    assert.deepStrictEqual(ruleIds(store, 0), ["r2", "r1"]);

    const restored = store.restoreGroupRulesOrder(0, initial);
    assert.strictEqual(restored, true);
    assert.deepStrictEqual(ruleIds(store, 0), initial);

    const failed = store.restoreGroupRulesOrder(0, ["missing"]);
    assert.strictEqual(failed, false);
  });

  it("addGroups prepends in source order and overwriteGroups resets state", async () => {
    const store = createStore([makeGroup("base")]);

    store.addGroups([makeGroup("g1"), makeGroup("g2")]);
    assert.deepStrictEqual(groupIds(store), ["g1", "g2", "base"]);
    assert.strictEqual(store.open_state.g1, undefined);
    assert.strictEqual(store.open_state.g2, undefined);

    store.toggleSelection("new1");
    store.toggleSelection("base");
    store.overwriteGroups([makeGroup("new1")]);
    assert.deepStrictEqual(groupIds(store), ["new1"]);
    assert.strictEqual(store.selectedIds.size, 0);
    assert.deepStrictEqual(store.open_state, { new1: true });

    // An ID that is in use gets replaced.
    store.addGroups([makeGroup("new1")]);
    assert.strictEqual(new Set(groupIds(store)).size, 2);
    assert.strictEqual(groupIds(store)[1], "new1");
  });

  it("imports more groups than a function takes arguments", () => {
    const store = createStore([makeGroup("base")]);
    const many = (name: string) => Array.from({ length: 200_000 }, (_, i) => makeGroup(name + i));
    store.addGroups(many("added"));
    assert.strictEqual(store.data.length, 200_001);
    assert.strictEqual(store.data[199_999].id, "added199999");
    assert.strictEqual(store.data[200_000].id, "base");
    store.overwriteGroups(many("replaced"));
    assert.strictEqual(store.data.length, 200_000);
    assert.strictEqual(store.data[0].id, "replaced0");
  });

  it("addRulesToGroup prepends rules and no-ops for empty or invalid target", async () => {
    const store = createStore([makeGroup("g1", [makeRule("r1")])]);

    store.addRulesToGroup(0, []);
    assert.deepStrictEqual(ruleIds(store, 0), ["r1"]);

    store.addRulesToGroup(0, [makeRule("r2"), makeRule("r3")]);
    assert.deepStrictEqual(ruleIds(store, 0), ["r2", "r3", "r1"]);

    store.addRulesToGroup(99, [makeRule("r4")]);
    assert.deepStrictEqual(ruleIds(store, 0), ["r2", "r3", "r1"]);
  });

  it("toConfigPayload returns detached snapshot of current groups", () => {
    const store = createStore([makeGroup("g1", [makeRule("r1")])]);

    const payload = store.toConfigPayload();
    payload.groups[0].name = "mutated";
    payload.groups[0].rules[0].name = "mutated-rule";

    assert.strictEqual(store.data[0].name, "group-g1");
    assert.strictEqual(store.data[0].rules[0].name, "r1");
  });
});
