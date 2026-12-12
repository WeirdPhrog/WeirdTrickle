import { interfaces } from "../data/interfaces.svelte";

import type { Group, Rule } from "../types";
import { randomDarkishColor } from "./colors";
import { randomId } from "./ids";

export function defaultGroup(): Group {
  return {
    enable: true,
    id: randomId(),
    interface: interfaces.list.at(0)?.id ?? "",
    name: "",
    color: randomDarkishColor(),
    rules: [],
  };
}

export function defaultRule(): Rule {
  return {
    enable: true,
    id: randomId(),
    name: "",
    rule: "",
    type: "namespace",
  };
}

export { randomId } from "./ids";
