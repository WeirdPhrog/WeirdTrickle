/** The drag in progress. An empty scope means that there is none. */
export const dnd_state = $state<{ source: any; source_scope: string }>({
  source: null,
  source_scope: "",
});
