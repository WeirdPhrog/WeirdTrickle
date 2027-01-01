import assert from "node:assert";
import { describe, it } from "node:test";

import { parseConfig } from "../../src/types";

const parse = (group: object) => parseConfig(JSON.stringify({ groups: [group] })).groups[0];

describe("parseConfig", () => {
  it("keeps valid fields", () => {
    const group = {
      id: "0123abcd",
      name: "Group",
      color: "#123456",
      interface: "nwg0",
      enable: false,
      rules: [{ id: "abcdef01", name: "Rule", rule: "a.test", type: "domain", enable: false }],
    };
    assert.deepEqual(parse(group), group);
  });

  it("fills in what an older or edited file lacks", () => {
    const { id, rules, ...group } = parse({ interface: "nwg0", rules: [{ rule: "a.test" }] });
    assert.deepEqual(group, { name: "", color: "#ffffff", interface: "nwg0", enable: true });
    assert.match(id, /^[0-9a-f]{8}$/);
    const [{ id: ruleId, ...rule }] = rules;
    assert.deepEqual(rule, { name: "", rule: "a.test", type: "namespace", enable: true });
    assert.match(ruleId, /^[0-9a-f]{8}$/);
  });

  it("replaces invalid ids", () => {
    for (const id of ["", "1234567", "123456789", "0123ABCD", "g1234567", 12345678, null]) {
      const group = parse({ id, interface: "nwg0", rules: [{ id, rule: "a.test" }] });
      for (const item of [group, group.rules[0]]) {
        assert.match(item.id, /^[0-9a-f]{8}$/);
        assert.notEqual(item.id, id);
      }
    }
  });

  it("rejects a file without groups, interfaces or patterns", () => {
    assert.throws(() => parseConfig("{}"));
    assert.throws(() => parse({ rules: [] }));
    assert.throws(() => parse({ interface: "nwg0", rules: [{ name: "Rule" }] }));
  });
});
