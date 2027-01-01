import { tick } from "svelte";

import { t } from "../../data/locale.svelte";
import { clamp, ListStore } from "../list-store.svelte";

import { type Group, type Rule } from "../../types";
import { defaultGroup, defaultRule } from "../../utils/defaults";
import { fetcher } from "../../utils/fetcher";
import { randomId } from "../../utils/ids";
import { type SortDirection, type SortField } from "../../utils/rule-sorter";
import {
  cloneGroupsWithNewIds as cloneGroupsWithNewIdsData,
  cloneGroupWithNewIds as cloneGroupWithNewIdsData,
  prependGroups as prependGroupsData,
  prependRules as prependRulesData,
  restoreGroupRulesOrder as restoreGroupRulesOrderData,
  sortGroupRules as sortGroupRulesData,
} from "./groups-data";
import { captureRuleMove } from "./rule-motion";

export const GROUPS_STORE_CONTEXT = Symbol("groups-store");

const IMPORT_RULES_CHUNK_SIZE = 300 as const;
const IMPORT_GROUPS_CLONE_CHUNK_SIZE = 20 as const;
const IMPORT_GROUPS_INSERT_CHUNK_SIZE = 25 as const;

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

export type GroupDuplicateConflict = {
  ruleId: string;
  ruleName: string;
  rulePattern: string;
  ruleType: string;
  groupId: string;
  groupName: string;
  groupColor: string;
  inCurrentGroup: boolean;
  duplicateKey: string;
  totalRulesWithSameKey: number;
};

export type RuleFocusRequest = {
  groupId: string;
  ruleId: string;
  nonce: number;
};

type DuplicateComputationResult = {
  duplicateRules: Set<string>;
  duplicateConflictsByGroup: Map<string, GroupDuplicateConflict[]>;
};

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

  // Imports yield between batches. Do not persist a partial draft.
  importing = $state(false);
  canSave = $derived(
    this.ready && !this.importing && !this.saving && this.tracker.isDirty && this.valid_rules,
  );

  duplicateRules = $state<Set<string>>(new Set());
  duplicateConflictsByGroup = $state<Map<string, GroupDuplicateConflict[]>>(new Map());
  highlightedRuleKey = $state<string | null>(null);
  ruleFocusRequest = $state<RuleFocusRequest | null>(null);

  #duplicateRuleIdsTimer: number | null = null;
  #highlightedRuleTimer: number | null = null;

  protected readonly itemsName = "groups";

  constructor() {
    super();
    this.setupEffects();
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

  protected afterLoad() {
    this.refreshDuplicateRuleIds();
  }

  protected onDataRevision() {
    this.scheduleDuplicateRuleIdsRefresh();
  }

  protected disposeTimers() {
    if (this.#duplicateRuleIdsTimer) {
      clearTimeout(this.#duplicateRuleIdsTimer);
      this.#duplicateRuleIdsTimer = null;
    }

    if (this.#highlightedRuleTimer) {
      clearTimeout(this.#highlightedRuleTimer);
      this.#highlightedRuleTimer = null;
    }
  }

  #sortDuplicateConflicts(conflicts: GroupDuplicateConflict[]) {
    conflicts.sort((a, b) => {
      const byKey = a.duplicateKey.localeCompare(b.duplicateKey);
      if (byKey !== 0) return byKey;

      if (a.inCurrentGroup !== b.inCurrentGroup) {
        return a.inCurrentGroup ? 1 : -1;
      }
      const byGroup = (a.groupName || "").localeCompare(b.groupName || "");
      if (byGroup !== 0) return byGroup;
      const byName = (a.ruleName || "").localeCompare(b.ruleName || "");
      if (byName !== 0) return byName;
      const byPattern = (a.rulePattern || "").localeCompare(b.rulePattern || "");
      if (byPattern !== 0) return byPattern;
      return a.ruleId.localeCompare(b.ruleId);
    });
  }

  #computeDuplicates(): DuplicateComputationResult {
    const duplicateRules = new Set<string>();
    const rulesByKey = new Map<
      string,
      { rule: Rule; groupId: string; groupName: string; groupColor: string }[]
    >();

    for (const group of this.data) {
      for (const rule of group.rules) {
        if (!rule.rule.trim()) continue;

        const isDomain =
          rule.type === "domain" || rule.type === "namespace" || rule.type === "wildcard";
        const key = `${rule.type}:${isDomain ? rule.rule.toLowerCase() : rule.rule}`;
        let rules = rulesByKey.get(key);
        if (!rules) {
          rules = [];
          rulesByKey.set(key, rules);
        }
        rules.push({
          rule,
          groupId: group.id,
          groupName: group.name,
          groupColor: group.color || "#ffffff",
        });
      }
    }

    const conflictsByKey = new Map<string, GroupDuplicateConflict[]>();
    const duplicateKeysByGroup = new Map<string, Set<string>>();

    for (const [key, rules] of rulesByKey) {
      if (rules.length < 2) continue;

      for (const entry of rules) {
        duplicateRules.add(ruleKey(entry.groupId, entry.rule.id));
        let keys = duplicateKeysByGroup.get(entry.groupId);
        if (!keys) {
          keys = new Set<string>();
          duplicateKeysByGroup.set(entry.groupId, keys);
        }
        keys.add(key);
      }

      conflictsByKey.set(
        key,
        rules.map((entry) => ({
          ruleId: entry.rule.id,
          ruleName: entry.rule.name,
          rulePattern: entry.rule.rule,
          ruleType: entry.rule.type,
          groupId: entry.groupId,
          groupName: entry.groupName,
          groupColor: entry.groupColor,
          inCurrentGroup: false,
          duplicateKey: key,
          totalRulesWithSameKey: rules.length,
        })),
      );
    }

    const duplicateConflictsByGroup = new Map<string, GroupDuplicateConflict[]>();

    for (const [groupId, keys] of duplicateKeysByGroup) {
      const conflicts: GroupDuplicateConflict[] = [];
      for (const key of keys) {
        const sameKeyConflicts = conflictsByKey.get(key);
        if (!sameKeyConflicts) continue;
        for (const conflict of sameKeyConflicts) {
          conflicts.push({
            ...conflict,
            inCurrentGroup: conflict.groupId === groupId,
          });
        }
      }
      this.#sortDuplicateConflicts(conflicts);
      duplicateConflictsByGroup.set(groupId, conflicts);
    }

    return { duplicateRules, duplicateConflictsByGroup };
  }

  #applyDuplicateComputation(result: DuplicateComputationResult) {
    this.duplicateRules = result.duplicateRules;
    this.duplicateConflictsByGroup = result.duplicateConflictsByGroup;
    if (this.highlightedRuleKey && !this.duplicateRules.has(this.highlightedRuleKey)) {
      this.highlightedRuleKey = null;
    }
  }

  refreshDuplicateRuleIds = () => {
    if (this.#duplicateRuleIdsTimer) {
      clearTimeout(this.#duplicateRuleIdsTimer);
      this.#duplicateRuleIdsTimer = null;
    }
    this.#applyDuplicateComputation(this.#computeDuplicates());
  };

  scheduleDuplicateRuleIdsRefresh = (delayMs = 120) => {
    if (typeof window === "undefined") {
      this.refreshDuplicateRuleIds();
      return;
    }

    if (this.#duplicateRuleIdsTimer) {
      clearTimeout(this.#duplicateRuleIdsTimer);
    }

    this.#duplicateRuleIdsTimer = window.setTimeout(() => {
      this.#duplicateRuleIdsTimer = null;
      this.#applyDuplicateComputation(this.#computeDuplicates());
    }, delayMs);
  };

  isRuleDuplicate = (groupId: string, ruleId: string) =>
    this.duplicateRules.has(ruleKey(groupId, ruleId));

  highlightRuleTemporarily = (groupId: string, ruleId: string, durationMs = 2200) => {
    const key = ruleKey(groupId, ruleId);
    if (!this.duplicateRules.has(key)) return false;

    if (this.#highlightedRuleTimer) {
      clearTimeout(this.#highlightedRuleTimer);
      this.#highlightedRuleTimer = null;
    }

    const applyHighlight = () => {
      this.highlightedRuleKey = key;

      if (typeof window === "undefined") return;

      this.#highlightedRuleTimer = window.setTimeout(() => {
        this.#highlightedRuleTimer = null;
        if (this.highlightedRuleKey === key) {
          this.highlightedRuleKey = null;
        }
      }, durationMs);
    };

    if (this.highlightedRuleKey === key) {
      this.highlightedRuleKey = null;
      if (typeof window !== "undefined") {
        requestAnimationFrame(() => applyHighlight());
      } else {
        applyHighlight();
      }
      return true;
    }

    applyHighlight();

    return true;
  };

  isRuleHighlighted = (groupId: string, ruleId: string) =>
    this.highlightedRuleKey === ruleKey(groupId, ruleId);

  requestRuleFocus = (groupId: string, ruleId: string) => {
    const groupIndex = this.data.findIndex((group) => group.id === groupId);
    if (groupIndex < 0) return false;

    this.forceVisibleRule(groupId, ruleId);
    this.performSearch();

    this.renderLimit = Math.max(this.renderLimit, groupIndex + 1);
    this.open_state[groupId] = true;

    const nonce = (this.ruleFocusRequest?.nonce ?? 0) + 1;
    this.ruleFocusRequest = { groupId, ruleId, nonce };
    return true;
  };

  consumeRuleFocus = (groupId: string, ruleId: string, nonce: number) => {
    const request = this.ruleFocusRequest;
    if (!request) return;
    if (request.groupId !== groupId || request.ruleId !== ruleId || request.nonce !== nonce) return;
    this.ruleFocusRequest = null;
  };

  getDuplicateConflictsForGroup = (groupId: string): GroupDuplicateConflict[] =>
    this.duplicateConflictsByGroup.get(groupId) ?? [];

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
    group.rules.splice(rule_index, 1);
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
      if (this.forcedRuleIdsByItem.get(sourceGroup.id)?.has(sourceId)) {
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

  deleteGroup = (index: number, confirmed = false) => {
    if (!confirmed && !confirm(t("Delete this group?"))) return;
    const removed = this.data[index];
    this.data.splice(index, 1);
    if (removed) delete this.open_state[removed.id];
    this.markOrderChanged();
  };

  cloneGroupWithNewIds(group: Group): Group {
    return cloneGroupWithNewIdsData(group);
  }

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

  async cloneGroupsWithNewIds(groups: Group[]) {
    return cloneGroupsWithNewIdsData(
      groups,
      () => this.#yieldToMain(),
      IMPORT_GROUPS_CLONE_CHUNK_SIZE,
    );
  }

  async addGroups(groups: Group[]) {
    if (!groups.length) return;
    await prependGroupsData(
      this.data,
      this.open_state,
      groups,
      () => this.#yieldToMain(),
      IMPORT_GROUPS_INSERT_CHUNK_SIZE,
    );
    this.markOrderChanged();
  }

  async overwriteGroups(groups: Group[]) {
    this.finishedCount = 0;
    this.renderLimit = 1;
    this.data.splice(0, this.data.length);
    this.open_state = {};
    await this.addGroups(groups);
    if (!groups.length) {
      this.markDataRevision();
    }
  }

  async addRulesToGroup(groupIndex: number, rules: Rule[]) {
    const group = this.data[groupIndex];
    if (!group || !rules.length) return;

    await prependRulesData(group, rules, () => this.#yieldToMain(), IMPORT_RULES_CHUNK_SIZE);
    this.open_state[group.id] = true;
    this.markOrderChanged();
  }

  async #yieldToMain() {
    if (typeof window === "undefined") return;
    await new Promise<void>((resolve) => {
      window.setTimeout(resolve, 0);
    });
  }
}
