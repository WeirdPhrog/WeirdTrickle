import assert from "node:assert";
import { test } from "node:test";

import { prependRules } from "../../src/modules/groups/groups-data";

test("import reserves existing and newly assigned rule IDs", async () => {
  const rule = { id: "11111111", enable: true, rule: "a.test", type: "domain", name: "" };
  const group = { rules: [rule] };
  await prependRules(group, [{ ...rule }, { ...rule }, { ...rule, id: "00000000" }]);
  const ids = new Set(group.rules.map((r) => r.id));
  assert.equal(ids.size, 4);
  assert(!ids.has("00000000"));
  assert.equal(rule.id, "11111111");
});
