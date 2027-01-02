import { type Group, type Rule } from "../../types";
import { randomId, reserveId } from "../../utils/ids";
import { sortRules, type SortDirection, type SortField } from "../../utils/rule-sorter";

export function cloneGroupsWithNewIds(groups: Group[]): Group[] {
  return groups.map((group) => {
    const ids = new Set<string>();
    const rules = group.rules.map((rule) => ({ ...rule, id: reserveId(ids) }));
    return { ...group, id: randomId(), rules };
  });
}

export function prependGroups(
  target: Group[],
  openState: Record<string, boolean>,
  groups: Group[],
) {
  const used = new Set(target.map((g) => g.id));
  for (const group of groups) group.id = reserveId(used, group.id);
  if (groups.length === 1) openState[groups[0].id] = true;
  replaceItems(target, groups.concat(target));
}

export function prependRules(group: Group, rules: Rule[]) {
  const used = new Set(group.rules.map((r) => r.id));
  for (const rule of rules) rule.id = reserveId(used, rule.id);
  replaceItems(group.rules, rules.concat(group.rules));
}

export function sortGroupRules(group: Group, field: SortField, direction: SortDirection) {
  const sorted = sortRules(group.rules, field, direction);
  replaceItems(group.rules, sorted);
}

export function restoreGroupRulesOrder(group: Group, ruleIds: string[]) {
  const ruleMap = new Map(group.rules.map((rule) => [rule.id, rule]));
  const orderedRules = ruleIds
    .map((id) => ruleMap.get(id))
    .filter((rule): rule is Rule => Boolean(rule));

  if (!orderedRules.length) return false;

  const orderedRuleIds = new Set(orderedRules.map((rule) => rule.id));
  const remainingRules = group.rules.filter((rule) => !orderedRuleIds.has(rule.id));

  replaceItems(group.rules, orderedRules.concat(remainingRules));
  return true;
}

function replaceItems<T>(target: T[], items: T[]) {
  // Keep the tracked array, without exceeding JavaScript's argument limit.
  // unshift() would move every old element again for each chunk.
  target.splice(0, target.length);
  for (let i = 0; i < items.length; i += 300) {
    target.push(...items.slice(i, i + 300));
  }
}
