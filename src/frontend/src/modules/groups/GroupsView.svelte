<script lang="ts">
  import { onMount, setContext } from "svelte";

  import BulkActions from "../../components/bulk/BulkActions.svelte";
  import PageControls from "../../components/layout/PageControls.svelte";
  import Placeholder from "../../components/ui/Placeholder.svelte";
  import { t } from "../../data/locale.svelte";
  import CardList from "../CardList.svelte";
  import GroupPanel from "./components/GroupPanel.svelte";
  import ImportConfigDialog from "./dialogs/ImportConfigDialog.svelte";
  import ImportRulesDialog from "./dialogs/ImportRulesDialog.svelte";
  import { GROUPS_STORE_CONTEXT, GroupsStore } from "./groups.svelte";

  import { parseConfig, type Group, type Rule } from "../../types";
  import { toast } from "../../utils/events";
  import { cloneGroupsWithNewIds } from "./groups-data";

  const store = new GroupsStore();
  setContext(GROUPS_STORE_CONTEXT, store);

  let importRulesModal = $state<{ open: boolean; groupIndex: number | null }>({
    open: false,
    groupIndex: null,
  });

  let importConfigModal = $state<{ open: boolean; fileName: string }>({
    open: false,
    fileName: "",
  });

  let importedGroups = $state<Group[]>([]);
  let pendingToast = $state<string | null>(null);

  function resetImportConfigModal() {
    importConfigModal = { open: false, fileName: "" };
    importedGroups = [];
  }

  function openImportRulesModal(groupIndex: number) {
    importRulesModal = { open: true, groupIndex };
  }

  function closeImportRulesModal() {
    importRulesModal = { open: false, groupIndex: null };
  }

  function exportConfig() {
    const payload = store.toConfigPayload();
    if (!payload.groups.length) {
      toast.warning(t("Empty config exported"));
    }
    const blob = new Blob([JSON.stringify(payload)], { type: "application/json" });
    const link = document.createElement("a");
    const url = URL.createObjectURL(blob);
    link.href = url;
    link.download = "config.mtrickle";
    document.body.appendChild(link);
    link.click();
    document.body.removeChild(link);
    setTimeout(() => URL.revokeObjectURL(url), 0);
  }

  function importConfig(event: Event) {
    const input = event?.currentTarget as HTMLInputElement;
    const file = input?.files?.[0];
    if (!file) {
      alert(t("Please select a CONFIG file to load."));
      return;
    }

    const reader = new FileReader();
    reader.onload = (event) => {
      try {
        const { groups } = parseConfig(event.target?.result as string);
        if (!groups?.length) {
          toast.error(t("Invalid config file"));
          return;
        }

        importedGroups = groups;
        importConfigModal = {
          open: true,
          fileName: file.name,
        };
      } catch (error) {
        console.error("Error parsing CONFIG:", error);
        toast.error(t("Invalid config file"));
      }
    };
    reader.onerror = (event) => {
      console.error("Error reading file:", event.target?.error);
      toast.error(t("Invalid config file"));
    };

    reader.readAsText(file);
    input.value = "";
  }

  function handleImportRules(event: CustomEvent<{ group_index: number; rules: Rule[] }>) {
    const { group_index, rules } = event.detail;
    if (!rules.length) return;
    store.addRulesToGroup(group_index, rules);
    pendingToast = t("Imported rules: ") + rules.length;
  }

  function handleImportConfig(payload: { groups: Group[]; replace: boolean }) {
    const groups = cloneGroupsWithNewIds(payload.groups);
    if (payload.replace) store.overwriteGroups(groups);
    else store.addGroups(groups);
    pendingToast = `${t("Config imported")}: ${groups.length}`;
  }

  $effect(() => {
    const message = pendingToast;
    if (!message) return;
    if (!store.isAllRendered) return;

    let cancelled = false;
    const fire = () => {
      if (cancelled) return;
      if (pendingToast !== message) return;
      toast.success(message);
      pendingToast = null;
    };

    if (typeof requestAnimationFrame === "function") {
      requestAnimationFrame(fire);
    } else {
      setTimeout(fire, 0);
    }

    return () => {
      cancelled = true;
    };
  });

  onMount(() => {
    void store.mount();
  });
</script>

<div class="groups-page">
  {#if store.ready}
    <PageControls
      actionsClass="group-controls-actions"
      controlsClass="group-controls"
      addLabel={t("Add Group")}
      canSave={store.canSave}
      exportLabel={t("Export Config")}
      importLabel={t("Import Config")}
      onAdd={() => store.addGroup()}
      onExport={exportConfig}
      onImport={importConfig}
      onSave={() => store.saveChanges()}
      saveButtonId="save-changes"
      saveLabel={store.saveLabel}
      bind:searchValue={store.searchValue}
      searchPlaceholder={t("Search groups and rules...")}
    />
  {/if}

  {#if store.fetchError}
    <Placeholder variant="error" minHeight="auto" subtitle={t("Check connection or try again")}>
      {t("Failed to load groups")}
    </Placeholder>
    <button class="retry-load" onclick={store.mount}>{t("Retry")}</button>
  {:else if !store.isAllRendered}
    <Placeholder variant="loading" minHeight="auto">
      {t("Loading groups...")}
    </Placeholder>
  {:else if store.noVisibleItems}
    <Placeholder variant="empty" minHeight="auto">
      {t("No matches found")}
    </Placeholder>
  {:else if store.isEmptyData}
    <Placeholder variant="empty" minHeight="auto" subtitle={t("Create a new group to get started")}>
      {t("No groups yet")}
    </Placeholder>
  {/if}

  <CardList {store} kind="group">
    {#snippet card(index)}
      <GroupPanel group_index={index} on:importRules={() => openImportRulesModal(index)} />
    {/snippet}
  </CardList>
</div>

<ImportRulesDialog
  open={importRulesModal.open}
  group_index={importRulesModal.groupIndex}
  on:close={closeImportRulesModal}
  on:import={handleImportRules}
/>

<ImportConfigDialog
  open={importConfigModal.open}
  groups={importedGroups}
  fileName={importConfigModal.fileName}
  onclose={resetImportConfigModal}
  onimport={handleImportConfig}
/>

{#if store.selectedItems.length}
  <BulkActions {store} includeDirect />
{/if}
