import assert from "node:assert";
import { describe, it } from "node:test";

import { installSvelteRunesMocks } from "../mocks/setup-svelte-runes";

installSvelteRunesMocks();

const { ChangeTracker } = await import("../../src/utils/change-tracker.svelte");

type RuleItem = {
  id: string;
  name: string;
  type: string;
  rule: string;
  enable: boolean;
};

const createItem = (overrides: Partial<RuleItem> = {}): RuleItem => ({
  id: "1",
  name: "Test Rule",
  type: "namespace",
  rule: "example.com",
  enable: true,
  ...overrides,
});

describe("ChangeTracker with IDs scoped to their parent", () => {
  it("keeps the original array baseline for unchanged rows after a partial sync", () => {
    const tracker = new ChangeTracker([
      { id: "a", name: "A", rules: [createItem({ id: "same" })] },
      { id: "b", name: "B", rules: [createItem({ id: "same" })] },
    ]);
    const [a, b] = tracker.data;
    a.rules[0].enable = false;
    tracker.acknowledgeUpdate(b, { name: "new" });
    assert.strictEqual(tracker.hasChangesIn(a.rules), true);
    assert.strictEqual(tracker.hasChangesIn(b.rules), false);
    a.rules[0].enable = true;
    assert.strictEqual(tracker.isDirty, false);
    b.rules[0].enable = false;
    assert.strictEqual(tracker.hasChangesIn(b.rules), true);
  });

  it("tracks a rule independently of a rule with the same ID in another group", () => {
    const tracker = new ChangeTracker([
      { id: "group1", rules: [createItem({ id: "shared", enable: true })] },
      { id: "group2", rules: [createItem({ id: "shared", enable: false })] },
    ]);

    tracker.data[0].rules[0].enable = false;
    assert.strictEqual(tracker.isDirty, true);
    tracker.data[0].rules[0].enable = true;
    assert.strictEqual(tracker.isDirty, false);
  });

  it("keeps both mutations when rules share an ID", () => {
    const tracker = new ChangeTracker([
      { id: "group1", rules: [createItem({ id: "shared", name: "First" })] },
      { id: "group2", rules: [createItem({ id: "shared", name: "Second" })] },
    ]);
    const [first, second] = tracker.data;
    first.rules[0].name = "Edited first";
    second.rules[0].name = "Edited second";
    second.rules[0].name = "Second";
    assert.strictEqual(tracker.isDirty, true);
    assert.strictEqual(tracker.hasChangesIn(first.rules), true);
    assert.strictEqual(tracker.hasChangesIn(second.rules), false);
  });

  it("acknowledging another parent's rules preserves a same-ID unsaved edit", () => {
    const tracker = new ChangeTracker([
      { id: "group1", rules: [createItem({ id: "shared" })] },
      { id: "group2", rules: [createItem({ id: "shared" })] },
    ]);
    const [first, second] = tracker.data;
    first.rules[0].enable = false;
    tracker.acknowledgeUpdate(second, { rules: [createItem({ id: "replacement" })] });
    assert.strictEqual(tracker.isDirty, true);
    assert.strictEqual(tracker.hasChangesIn(first.rules), true);
    assert.strictEqual(tracker.hasChangesIn(second.rules), false);
  });

  it("knows the saved values of an item deleted after a partial update", () => {
    const tracker = new ChangeTracker([
      { id: "group1", lastUpdate: 0, rules: [createItem({ id: "shared" })] },
      { id: "group2", lastUpdate: 0, rules: [createItem({ id: "shared" })] },
    ]);
    tracker.acknowledgeUpdate(tracker.data[1], { lastUpdate: 10 });
    tracker.data.pop();
    assert.strictEqual(tracker.savedItems[1].lastUpdate, 10);
    assert.strictEqual(tracker.isDirty, true);
  });
});

describe("ChangeTracker", () => {
  const getComplexData = () => [
    {
      id: "g1",
      name: "Group 1",
      rules: [createItem({ id: "r1" }), createItem({ id: "r2" })],
    },
    { id: "g2", name: "Group 2", rules: [] as RuleItem[] },
  ];

  it("starts clean", () => {
    const tracker = new ChangeTracker([createItem()]);
    assert.strictEqual(tracker.isDirty, false);
  });

  it("returns to clean when an edit is reverted", () => {
    const tracker = new ChangeTracker(getComplexData());
    const [group] = tracker.data;
    group.name = "New";
    group.rules[1].name = "New";
    assert.strictEqual(tracker.isDirty, true);
    group.name = "Group 1";
    assert.strictEqual(tracker.isDirty, true);
    group.rules[1].name = "Test Rule";
    assert.strictEqual(tracker.isDirty, false);
  });

  it("returns to clean when an added object is removed", () => {
    const tracker = new ChangeTracker(getComplexData());
    const rules = tracker.data[1].rules;
    rules.push(createItem({ id: "new" }));
    assert.strictEqual(tracker.isDirty, true);
    rules[0].name = "Edited before the removal";
    rules.pop();
    assert.strictEqual(tracker.isDirty, false);
  });

  it("returns to clean when a deleted object comes back", () => {
    const tracker = new ChangeTracker(getComplexData());
    const rules = tracker.data[0].rules;
    const removed = rules.shift()!;
    assert.strictEqual(tracker.isDirty, true);
    rules.push(removed);
    assert.strictEqual(tracker.isDirty, true);
    rules.reverse();
    assert.strictEqual(tracker.isDirty, false);
  });

  it("keeps tracking an object that is moved to another list", () => {
    for (const take of [
      (rules: RuleItem[]) => rules.splice(1, 1)[0],
      (rules: RuleItem[]) => rules.pop()!,
      (rules: RuleItem[]) => rules.reverse().shift()!,
    ]) {
      const tracker = new ChangeTracker(getComplexData());
      const [first, second] = tracker.data;
      const moved = take(first.rules);
      moved.id = "changed";
      second.rules.push(moved);
      first.rules.push(second.rules.pop()!);
      assert.strictEqual(tracker.isDirty, true);
      first.rules[1].name = "New";
      first.rules[1].name = "Test Rule";
      assert.strictEqual(tracker.isDirty, true);
      first.rules[1].id = "r2";
      assert.strictEqual(tracker.isDirty, false);
    }
  });

  it("counts a new order as a change", () => {
    const tracker = new ChangeTracker(getComplexData());
    tracker.data.reverse();
    assert.strictEqual(tracker.isDirty, true);
    tracker.data.reverse();
    assert.strictEqual(tracker.isDirty, false);
  });

  it("tells edits of rules from those of other fields", () => {
    const tracker = new ChangeTracker(getComplexData());
    const changesRules = (edit: () => void) => {
      const before = tracker.rulesVersion;
      edit();
      return tracker.rulesVersion !== before;
    };
    const [first, second] = tracker.data;
    assert.strictEqual(
      changesRules(() => (first.name = "New")),
      false,
    );
    assert.strictEqual(tracker.isDirty, true);
    for (const edit of [
      () => (first.rules[0].rule = "new.example.com"),
      () => (first.rules[0].enable = false),
      () => first.rules.push(createItem({ id: "r3" })),
      () => first.rules.reverse(),
      () => (first.rules[0] = createItem({ id: "r4" })),
      () => (first.rules.length = 1),
      () => (second.rules = [createItem({ id: "r5" })]),
      () => tracker.data.reverse(),
      () => tracker.data.pop(),
      () => tracker.acknowledgeUpdate(tracker.data[0], { rules: [] }),
      () => tracker.acknowledgeNewItem({ id: "g3", name: "Group 3", rules: [createItem()] }),
    ]) {
      assert.strictEqual(changesRules(edit), true, String(edit));
    }
  });

  describe("values that the server has stored already", () => {
    it("makes an updated item clean, whatever its replaced rows were", () => {
      const tracker = new ChangeTracker(getComplexData());
      const [group] = tracker.data;
      const [edited, deleted] = group.rules;
      edited.name = "Edited";
      deleted.name = "Edited";
      group.rules.pop();
      tracker.acknowledgeUpdate(group, { rules: [createItem({ id: "server" })] });
      assert.deepStrictEqual(
        group.rules.map((rule) => rule.id),
        ["server"],
      );
      assert.strictEqual(tracker.isDirty, false);
      edited.name = "Edited in a row that is gone";
      assert.strictEqual(tracker.isDirty, false);
      group.rules[0].name = "Edited";
      assert.strictEqual(tracker.isDirty, true);
    });

    it("keeps other unsaved fields of an updated item", () => {
      const tracker = new ChangeTracker(getComplexData());
      const [group] = tracker.data;
      group.name = "Unsaved";
      tracker.acknowledgeUpdate(group, { rules: [] });
      assert.strictEqual(group.name, "Unsaved");
      assert.strictEqual(tracker.isDirty, true);
      group.name = "Group 1";
      assert.strictEqual(tracker.isDirty, false);
    });

    it("adds an item without touching a pending deletion", () => {
      const tracker = new ChangeTracker(getComplexData());
      const { rulesVersion } = tracker;
      tracker.acknowledgeNewItem({ id: "g3", name: "Group 3", rules: [createItem()] });
      assert.notStrictEqual(tracker.rulesVersion, rulesVersion);
      assert.strictEqual(tracker.isDirty, false);
      tracker.data[2].rules[0].name = "Edited";
      assert.strictEqual(tracker.isDirty, true);
      tracker.data[2].rules[0].name = "Test Rule";

      const removed = tracker.data.shift()!;
      tracker.acknowledgeNewItem({ id: "g4", name: "Group 4", rules: [] });
      assert.strictEqual(tracker.isDirty, true);
      assert.deepStrictEqual(
        tracker.savedItems.map((item) => item.id),
        ["g1", "g2", "g3", "g4"],
      );
      tracker.data.unshift(removed);
      assert.strictEqual(tracker.isDirty, false);
    });
  });

  it("agrees with a comparison of the whole list after random edits", () => {
    type Row = { key: number; id: string; text: string; note?: string };
    type Item = { key: number; id: string; name: string; rows: Row[] };
    let keys = 0;
    let seed = 1;
    const random = (limit: number) => {
      seed = (seed * 48271) % 2147483647;
      return seed % limit;
    };
    // The key tells rows with the same ID apart.
    const row = (): Row => ({
      key: ++keys,
      id: `r${keys % 2}`,
      text: "0",
      ...(keys % 3 && { note: "0" }),
    });
    const item = (): Item => ({ key: ++keys, id: `g${keys}`, name: "0", rows: [row(), row()] });
    const copy = <T>(value: T): T => JSON.parse(JSON.stringify(value));
    const same = (a: unknown, b: unknown) => JSON.stringify(a) === JSON.stringify(b);

    for (let run = 0; run < 500; run++) {
      const tracker = new ChangeTracker([item(), item(), item()]);
      const { data } = tracker;
      const saved = copy(data);
      const edits: string[] = [];
      for (let step = 0; step < 10; step++) {
        const [from, to] = [data[random(data.length)], data[random(data.length)]];
        const index = random(from.rows.length + 1);
        const edited = from.rows[index] ?? row();
        const edit = [
          () => (from.name = String(random(2))),
          () => (edited.text = String(random(2))),
          () => (edited.note === undefined ? (edited.note = "0") : delete edited.note),
          () => from.rows.unshift(row()),
          () => to.rows.splice(random(3), 0, ...from.rows.splice(index, 1)),
          () => from.rows.splice(0, from.rows.length, ...[...from.rows].reverse()),
          () => (from.rows[index] = edited),
          () => data.push(...data.splice(random(data.length), 1)),
          () => {
            const fields = { rows: [row(), row()] };
            Object.assign(saved.find(({ key }) => key === from.key)!, copy(fields));
            tracker.acknowledgeUpdate(from, fields);
          },
          () => {
            const added = item();
            saved.push(copy(added));
            tracker.acknowledgeNewItem(added);
          },
        ][random(10)];
        edit();
        edits.push(edit.toString());
        assert.strictEqual(tracker.isDirty, !same(data, saved), edits.join("\n"));
        for (const { key, rows } of data) {
          const before = saved.find((item) => item.key === key)!.rows;
          assert.strictEqual(tracker.hasChangesIn(rows), !same(rows, before), edits.join("\n"));
        }
      }
    }
  });
});
