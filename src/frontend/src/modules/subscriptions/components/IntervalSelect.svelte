<script lang="ts">
  import Select from "../../../components/ui/Select.svelte";
  import { t } from "../../../data/locale.svelte";

  let { interval = $bindable(), ...rest }: { interval?: number; class: string; id?: string } =
    $props();

  const options = $derived([
    { value: "3600", label: t("hour") },
    { value: "21600", label: t("6 hours") },
    { value: "86400", label: t("day") },
    { value: "604800", label: t("week") },
  ]);
</script>

<Select
  {options}
  bind:selected={() => String(interval ?? 86400), (value) => (interval = Number(value))}
  ariaLabel={t("Update every")}
  {...rest}
/>
