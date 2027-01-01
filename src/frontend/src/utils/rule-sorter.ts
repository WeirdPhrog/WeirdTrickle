import type { Rule } from "../types";

export type SortField = "pattern" | "name";
export type SortDirection = "asc" | "desc";

// Keys are compared element by element. Rules of different kinds differ in the
// first element, so the others are only compared with those of the same kind.
type SortKey = (string | number)[];

const SECOND_LEVEL_TLD_HINTS = new Set(["co", "com", "net", "org", "gov", "edu", "ac"]);

// Thai ignores punctuation by default, and *.a.com would equal ?.a.com.
const { compare } = new Intl.Collator(undefined, { ignorePunctuation: false });

function patternKey({ type, rule }: Rule): SortKey {
  const pattern = rule.trim();
  switch (type) {
    case "subnet": {
      // Something that is no number counts as 0: NaN would compare as equal to everything.
      const [ip, mask = "32"] = pattern.split("/");
      const address = ip.split(".").reduce((value, octet) => value * 256 + (Number(octet) || 0), 0);
      return [0, address, -(Number(mask) || 0), pattern];
    }
    case "subnet6":
      return [1, pattern];
    case "domain":
    case "namespace":
    case "wildcard":
      return [2, ...domainKey(pattern), type, pattern];
    default:
      return [3, pattern];
  }
}

// Subdomains follow their domain, deeper ones later; a wildcard follows the name itself.
function domainKey(pattern: string): SortKey {
  const name = pattern.replace(/^[*?]+\.?/, "").toLowerCase();
  const labels = name.split(".");
  let tld = "";
  if (labels.length > 1) {
    const hasTwoPartTld =
      labels.length > 2 &&
      SECOND_LEVEL_TLD_HINTS.has(labels[labels.length - 2]) &&
      labels[labels.length - 1].length === 2;
    tld = labels.splice(hasTwoPartTld ? -2 : -1).join(".");
  }
  const base = labels.pop()!;
  return [base, tld, labels.length, labels.join("."), /^[*?]/.test(pattern) ? 1 : 0];
}

function compareKeys(a: SortKey, b: SortKey) {
  for (let i = 0; i < a.length; i++) {
    const [x, y] = [a[i], b[i]];
    const order = typeof x === "number" ? x - Number(y) : compare(x, String(y));
    if (order) return order;
  }
  return 0;
}

export function sortRules(rules: Rule[], field: SortField, direction: SortDirection): Rule[] {
  const sorted = rules
    .map((rule) => ({ rule, key: field === "name" ? [rule.name] : patternKey(rule) }))
    .sort((a, b) => compareKeys(a.key, b.key))
    .map(({ rule }) => rule);
  return direction === "desc" ? sorted.reverse() : sorted;
}
