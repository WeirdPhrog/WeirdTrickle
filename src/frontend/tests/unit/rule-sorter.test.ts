import assert from "node:assert";
import { describe, it } from "node:test";

import type { Rule } from "../../src/types";
import { sortRules } from "../../src/utils/rule-sorter";

const rules = (items: [type: string, rule: string, name?: string][]): Rule[] =>
  items.map(([type, rule, name = ""], i) => ({ id: String(i), type, rule, name, enable: true }));

// Every item is first once, and the others are in the right order or reversed.
const orders = <T>(items: T[]) =>
  items.flatMap((_, i) => {
    const rotated = [...items.slice(i), ...items.slice(0, i)];
    return [rotated, [...rotated].reverse()];
  });

describe("Rule Sorter", () => {
  const byPattern = rules([
    ["subnet", "9.0.0.0/8"],
    ["subnet", "10.0.0.0"], // The same as /32.
    ["subnet", "10.0.0.0/32"],
    ["subnet", "10.0.0.0/16"],
    ["subnet", "10.0.0.0/8"],
    ["subnet", "192.168.1.0/24"],
    ["subnet6", "2001:db8::/32"],
    ["subnet6", "fd00::/8"],
    // Domains by their own name, then by the zone, then subdomains by depth.
    ["namespace", "co.uk"],
    ["domain", "day.com"],
    ["namespace", "example.co.uk"],
    ["domain", "www.EXAMPLE.CO.UK"],
    ["domain", "example.com"],
    ["namespace", "example.com"],
    ["wildcard", "?.example.com"],
    ["wildcard", "*.example.com"],
    ["domain", "b.example.com"],
    ["wildcard", "*.b.example.com"],
    ["domain", "mail.example.com"],
    ["namespace", "www.example.com"],
    ["domain", "a.b.example.com"],
    ["domain", "example.org"],
    ["domain", " google.com"],
    ["namespace", "localhost"],
    ["unknown", "a.example.com"],
  ]);

  it("sorts by pattern, whatever the order before", () => {
    for (const order of orders(byPattern)) {
      assert.deepEqual(sortRules(order, "pattern", "asc"), byPattern);
      assert.deepEqual(sortRules(order, "pattern", "desc"), [...byPattern].reverse());
    }
  });

  it("keeps valid subnets in order beside an invalid one", () => {
    const subnets = rules([
      ["subnet", "10.0.0.0/8"],
      ["subnet", "20.0.0.0/24"],
      ["subnet", "30.0.0.0/8"],
    ]);
    const [invalid] = rules([["subnet", "google.com/16"]]);
    for (const order of orders([...subnets, invalid])) {
      const sorted = sortRules(order, "pattern", "asc").filter((rule) => rule !== invalid);
      assert.deepEqual(sorted, subnets);
    }
  });

  it("sorts by name and leaves the given list alone", () => {
    const [b, a, c] = rules([
      ["domain", "1.test", "B"],
      ["domain", "2.test", "a"],
      ["domain", "3.test", "C"],
    ]);
    const given = [b, a, c];
    assert.deepEqual(sortRules(given, "name", "asc"), [a, b, c]);
    assert.deepEqual(sortRules(given, "name", "desc"), [c, b, a]);
    assert.deepEqual(given, [b, a, c]);
  });
});
