import { type Group, type Rule } from "../../types";
import { randomId, reserveId } from "../../utils/ids";
import { sortRules, type SortDirection, type SortField } from "../../utils/rule-sorter";

export type YieldToMain = () => Promise<void>;

export function cloneGroupWithNewIds(group: Group): Group {
  const ids = new Set<string>();
  return {
    ...group,
    id: randomId(),
    rules: group.rules.map((rule) => ({
      ...rule,
      id: reserveId(ids),
    })),
  };
}

export async function cloneGroupsWithNewIds(
  groups: Group[],
  yieldToMain?: YieldToMain,
  chunkSize = 20,
) {
  const cloned: Group[] = [];
  const groupIds = new Set<string>();
  const now =
    typeof performance !== "undefined" && typeof performance.now === "function"
      ? () => performance.now()
      : () => Date.now();
  let lastYieldAt = now();
  const maybeYield = async (force = false) => {
    if (!yieldToMain) return;
    if (force || now() - lastYieldAt > 8) {
      await yieldToMain();
      lastYieldAt = now();
    }
  };

  for (let i = 0; i < groups.length; i += chunkSize) {
    const end = Math.min(i + chunkSize, groups.length);
    for (let index = i; index < end; index++) {
      const source = groups[index];
      const clonedRules: Rule[] = [];
      const ruleIds = new Set<string>();

      for (let ruleIndex = 0; ruleIndex < source.rules.length; ruleIndex++) {
        clonedRules.push({
          ...source.rules[ruleIndex],
          id: reserveId(ruleIds),
        });
        if (ruleIndex < source.rules.length - 1) {
          await maybeYield();
        }
      }

      cloned.push({
        ...source,
        id: reserveId(groupIds),
        rules: clonedRules,
      });

      if (index < groups.length - 1) {
        await maybeYield();
      }
    }
    if (end < groups.length) {
      await maybeYield(true);
    }
  }

  return cloned;
}

export async function prependGroups(
  target: Group[],
  openState: Record<string, boolean>,
  groups: Group[],
  yieldToMain?: YieldToMain,
  chunkSize = 25,
) {
  const used = new Set(target.map((g) => g.id));
  for (const group of groups) group.id = reserveId(used, group.id);
  for (let end = groups.length; end > 0; end -= chunkSize) {
    const start = Math.max(0, end - chunkSize);
    const chunk = groups.slice(start, end);

    target.unshift(...chunk);
    for (let i = 0; i < chunk.length; i++) {
      openState[chunk[i].id] = true;
    }

    if (yieldToMain && start > 0) {
      await yieldToMain();
    }
  }
}

export async function prependRules(
  group: Group,
  rules: Rule[],
  yieldToMain?: YieldToMain,
  chunkSize = 300,
) {
  const used = new Set(group.rules.map((r) => r.id));
  for (const rule of rules) rule.id = reserveId(used, rule.id);
  for (let end = rules.length; end > 0; end -= chunkSize) {
    const start = Math.max(0, end - chunkSize);
    const chunk = rules.slice(start, end);

    group.rules.unshift(...chunk);

    if (yieldToMain && start > 0) {
      await yieldToMain();
    }
  }
}

export function sortGroupRules(group: Group, field: SortField, direction: SortDirection) {
  const sorted = sortRules(group.rules, field, direction);
  replaceRules(group.rules, sorted);
}

export function restoreGroupRulesOrder(group: Group, ruleIds: string[]) {
  const ruleMap = new Map(group.rules.map((rule) => [rule.id, rule]));
  const orderedRules = ruleIds
    .map((id) => ruleMap.get(id))
    .filter((rule): rule is Rule => Boolean(rule));

  if (!orderedRules.length) return false;

  const orderedRuleIds = new Set(orderedRules.map((rule) => rule.id));
  const remainingRules = group.rules.filter((rule) => !orderedRuleIds.has(rule.id));

  replaceRules(group.rules, orderedRules.concat(remainingRules));
  return true;
}

function replaceRules(target: Rule[], rules: Rule[]) {
  // Keep the tracked array, without exceeding JavaScript's argument limit.
  target.splice(0, target.length);
  for (let i = 0; i < rules.length; i += 300) {
    target.push(...rules.slice(i, i + 300));
  }
}

export function toConfigPayload(groups: Group[]) {
  return { groups: structuredClone(groups) };
}
