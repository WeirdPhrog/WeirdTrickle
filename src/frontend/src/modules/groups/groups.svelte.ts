import { tick } from "svelte";

import { t } from "../../data/locale.svelte";
import { clamp, ListStore } from "../list-store.svelte";

import { type Group, type Rule } from "../../types";
import { defaultGroup, defaultRule } from "../../utils/defaults";
import { fetcher } from "../../utils/fetcher";
import { randomId } from "../../utils/ids";
import { type SortDirection, type SortField } from "../../utils/rule-sorter";
import {
  prependGroups,
  prependRules,
  restoreGroupRulesOrder as restoreGroupRulesOrderData,
  sortGroupRules as sortGroupRulesData,
} from "./groups-data";
import { captureRuleMove } from "./rule-motion";

export const GROUPS_STORE_CONTEXT = Symbol("groups-store");

// Rule IDs are unique only within their group.
export const ruleKey = (groupId: string, ruleId: string) => groupId + ":" + ruleId;

export type GroupDragData = {
  group_id: string;
  group_index: number;
  name: string;
  color: string;
  count: number;
};

export type GroupDropSlotData = {
  group_index: number;
  insert: "before" | "after";
};

/** One of several rules with the same type and pattern. */
export type DuplicateRule = { group: Group; rule: Rule };

export class GroupsStore extends ListStore<Group> {
  // Never drop a saved or imported rule when its pattern is cleared.
  #placeholders = new WeakSet<Rule>();

  isPlaceholder(rule: Rule) {
    return (
      !rule.rule.trim() &&
      !rule.name &&
      rule.enable &&
      rule.type === "namespace" &&
      this.#placeholders.has(rule)
    );
  }

  protected override invalidRule(rule: Rule) {
    return super.invalidRule(rule) && !this.isPlaceholder(rule);
  }

  protected override snapshotForSave() {
    const groups = super.snapshotForSave();
    for (const [i, group] of groups.entries()) {
      if (group.rules.some((rule) => !rule.rule.trim())) {
        const rules = this.data[i].rules;
        group.rules = group.rules.filter((_, j) => !this.isPlaceholder(rules[j]));
      }
    }
    return groups;
  }

  canSave = $derived(this.ready && !this.saving && this.tracker.isDirty && this.valid_rules);

  // For each group, all copies of each of its duplicate rules
  #duplicates = $state.raw(new Map<string, Set<DuplicateRule[]>>());
  #duplicateRules = $state.raw(new Set<string>());
  highlightedRuleKey = $state<string | null>(null);
  ruleFocusRequest = $state.raw<{ groupId: string; ruleId: string } | null>(null);

  protected readonly itemsName = "groups";

  constructor() {
    super();

    $effect(() => {
      this.tracker;
      this.dataRevision;
      const timer = setTimeout(this.refreshDuplicates, 120);
      return () => clearTimeout(timer);
    });

    $effect(() => {
      if (!this.highlightedRuleKey) return;
      const timer = setTimeout(() => (this.highlightedRuleKey = null), 2200);
      return () => clearTimeout(timer);
    });
  }

  protected async fetchItems() {
    const response = await fetcher.get<{ groups: Group[]; revision?: string }>(
      "/groups?with_rules=true",
    );
    this.revision = response.revision;
    return response.groups;
  }

  protected async persist(groups: Group[]) {
    const saved = await fetcher.put<{ groups?: Group[]; revision?: string }>(
      this.versioned("/groups?save=true"),
      { groups },
    );
    this.revision = saved.revision;
    return saved.groups ?? groups;
  }

  refreshDuplicates = () => {
    const rulesByPattern = new Map<string, DuplicateRule[]>();
    for (const group of this.data) {
      for (const rule of group.rules) {
        if (!rule.rule.trim()) continue;
        const key = `${rule.type}:${rule.rule.toLowerCase()}`;
        const copies = rulesByPattern.get(key);
        if (copies) copies.push({ group, rule });
        else rulesByPattern.set(key, [{ group, rule }]);
      }
    }

    const duplicates = new Map<string, Set<DuplicateRule[]>>();
    const duplicateRules = new Set<string>();
    for (const copies of rulesByPattern.values()) {
      if (copies.length < 2) continue;
      for (const { group, rule } of copies) {
        duplicateRules.add(ruleKey(group.id, rule.id));
        duplicates.set(group.id, (duplicates.get(group.id) ?? new Set()).add(copies));
      }
    }
    this.#duplicates = duplicates;
    this.#duplicateRules = duplicateRules;
  };

  isRuleDuplicate = (groupId: string, ruleId: string) =>
    this.#duplicateRules.has(ruleKey(groupId, ruleId));

  hasDuplicates = (groupId: string) => this.#duplicates.has(groupId);

  // Sorted by pattern, with the copies in other groups first
  getDuplicates = (groupId: string) =>
    [...(this.#duplicates.get(groupId) ?? [])]
      .sort(([a], [b]) => a.rule.rule.localeCompare(b.rule.rule))
      .map((copies) =>
        [...copies].sort((a, b) => Number(a.group.id === groupId) - Number(b.group.id === groupId)),
      );

  showDuplicate = (groupId: string, ruleId: string) => {
    // A new frame restarts the animation of a rule that is highlighted already.
    this.highlightedRuleKey = null;
    requestAnimationFrame(() => (this.highlightedRuleKey = ruleKey(groupId, ruleId)));
    this.requestRuleFocus(groupId, ruleId);
  };

  isRuleHighlighted = (groupId: string, ruleId: string) =>
    this.highlightedRuleKey === ruleKey(groupId, ruleId);

  requestRuleFocus = (groupId: string, ruleId: string) => {
    this.forceVisibleRule(groupId, ruleId);
    this.performSearch();
    this.open_state[groupId] = true;
    this.ruleFocusRequest = { groupId, ruleId };
  };

  async addRuleToGroup(group_index: number, rule: Rule, focus = false) {
    const group = this.data[group_index];
    if (!group) return;
    while (group.rules.some((item) => item.id === rule.id)) rule.id = randomId();
    group.rules.unshift(rule);
    if (!rule.rule && !rule.name) this.#placeholders.add(group.rules[0]);
    if (this.invalidRule(group.rules[0])) this.valid_rules = false;
    this.forceVisibleRule(group.id, rule.id);
    this.markOrderChanged();
    if (!focus) return;
    await tick();
    const el = document.querySelector(
      `.rule[data-group-uuid="${group.id}"][data-uuid="${rule.id}"]`,
    );
    if (el) {
      el.querySelector<HTMLInputElement>("div.name input")?.focus();
      this.checkRulesValidityState();
    }
  }

  deleteRuleFromGroup = (group_index: number, rule_index: number) => {
    const group = this.data[group_index];
    if (!group) return;
    // Another group may have a rule with the same ID, which can move here later.
    const [removed] = group.rules.splice(rule_index, 1);
    if (removed) this.forcedRuleIdsByItem.get(group.id)?.delete(removed.id);
    this.markOrderChanged();
  };

  changeRuleIndex(
    from_group_index: number,
    from_rule_index: number,
    to_group_index: number,
    to_rule_index: number,
    to_rule_id?: string,
    insert: "before" | "after" = "before",
  ) {
    const sourceGroup = this.data[from_group_index];
    const targetGroup = this.data[to_group_index];

    if (!sourceGroup || !targetGroup) return;

    const isSameGroup = from_group_index === to_group_index;

    const sourceRules = sourceGroup.rules;
    const targetRules = targetGroup.rules;

    if (!sourceRules.length) return;

    const fromIndex = clamp(from_rule_index, 0, sourceRules.length - 1);
    const animateMove = captureRuleMove(sourceRules[fromIndex].id);
    const [movedRule] = sourceRules.splice(fromIndex, 1);
    if (!movedRule) return;

    if (!isSameGroup) {
      const sourceId = movedRule.id;
      // IDs may overlap across groups, but must stay unique within the target.
      if (targetRules.some((rule) => rule.id === sourceId)) {
        const targetIds = new Set(targetRules.map((rule) => rule.id));
        do {
          movedRule.id = randomId();
        } while (targetIds.has(movedRule.id));
      }
      if (this.forcedRuleIdsByItem.get(sourceGroup.id)?.delete(sourceId)) {
        this.forceVisibleRule(targetGroup.id, movedRule.id);
      }
    }

    let anchorIndex =
      to_rule_id && to_rule_id.length > 0 ? targetRules.findIndex((r) => r.id === to_rule_id) : -1;

    if (anchorIndex === -1 && targetRules.length > 0) {
      anchorIndex = clamp(to_rule_index, 0, targetRules.length - 1);
      if (isSameGroup && fromIndex < anchorIndex) {
        anchorIndex -= 1;
      }
    }

    let insertIndex: number;
    if (anchorIndex === -1) {
      insertIndex = insert === "after" ? targetRules.length : 0;
    } else {
      insertIndex = insert === "after" ? anchorIndex + 1 : anchorIndex;
    }

    insertIndex = clamp(insertIndex, 0, targetRules.length);
    targetRules.splice(insertIndex, 0, movedRule);

    this.markOrderChanged();
    void animateMove();
  }

  canDropGroup = (source: GroupDragData, target: GroupDropSlotData) => {
    const slot = target.group_index + (target.insert === "after" ? 1 : 0);
    return source.group_index !== slot && source.group_index + 1 !== slot;
  };

  handleGroupSlotDrop = (source: GroupDragData, target: GroupDropSlotData) => {
    if (!this.canDropGroup(source, target)) return;
    const { group_index: from_index } = source;
    const { group_index: to_index, insert } = target;
    if (from_index === to_index && insert !== "after") return;
    this.changeIndex(from_index, to_index, insert);
  };

  async addGroup() {
    const group = defaultGroup();
    while (this.data.some((item) => item.id === group.id)) group.id = randomId();
    this.data.unshift(group);
    this.open_state[group.id] = true;
    this.markDataRevision();
    this.forceVisibleGroup(group.id);
    await this.addRuleToGroup(0, defaultRule(), false);
    await tick();
    const el = document.querySelector(`.group-header[data-group-index="0"]`);
    el?.querySelector<HTMLInputElement>("input.group-name")?.focus();
  }

  deleteGroup = (index: number) => {
    if (confirm(t("Delete this group?"))) this.removeItems([this.data[index].id]);
  };

  sortGroupRules(groupIndex: number, field: SortField, direction: SortDirection) {
    const group = this.data[groupIndex];
    if (!group) return false;
    sortGroupRulesData(group, field, direction);
    this.markOrderChanged();
    return true;
  }

  restoreGroupRulesOrder(groupIndex: number, ruleIds: string[]) {
    const group = this.data[groupIndex];
    if (!group) return false;

    const restored = restoreGroupRulesOrderData(group, ruleIds);
    if (!restored) return false;
    this.markOrderChanged();
    return true;
  }

  toConfigPayload() {
    return { groups: this.snapshotForSave() };
  }

  addGroups(groups: Group[]) {
    if (!groups.length) return;
    prependGroups(this.data, this.open_state, groups);
    this.markOrderChanged();
  }

  overwriteGroups(groups: Group[]) {
    this.data.splice(0, this.data.length);
    this.open_state = {};
    this.addGroups(groups);
  }

  addRulesToGroup(groupIndex: number, rules: Rule[]) {
    const group = this.data[groupIndex];
    if (!group || !rules.length) return;

    prependRules(group, rules);
    this.open_state[group.id] = true;
    this.markOrderChanged();
  }
}
