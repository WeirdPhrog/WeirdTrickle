import {
  array,
  boolean,
  fallback,
  object,
  optional,
  parse,
  pipe,
  regex,
  string,
  type InferOutput,
} from "valibot";

import { randomId } from "./utils/ids";

// An imported file may lack ids, names and colours or have invalid ones.
const IdSchema = fallback(pipe(string(), regex(/^[0-9a-f]{8}$/)), () => randomId());

const RuleSchema = object({
  enable: fallback(boolean(), true),
  id: IdSchema,
  name: fallback(string(), ""),
  rule: string(),
  type: fallback(string(), "namespace"),
});
export type Rule = InferOutput<typeof RuleSchema>;

const GroupSchema = object({
  id: IdSchema,
  name: fallback(string(), ""),
  color: fallback(optional(string()), "#ffffff"),
  interface: string(),
  enable: fallback(boolean(), true),
  rules: array(RuleSchema),
});
export type Group = InferOutput<typeof GroupSchema>;

export type SubscriptionRule = Omit<Rule, "name">;

export type Subscription = {
  id: string;
  name: string;
  interface: string;
  enable: boolean;
  rules: SubscriptionRule[];
  url: string;
  rulesRevision?: string;
  lastUpdate?: number;
  interval?: number;
};

const ConfigSchema = object({
  groups: array(GroupSchema),
});
export type Config = InferOutput<typeof ConfigSchema>;

export function parseConfig(json: string): Config {
  return parse(ConfigSchema, JSON.parse(json));
}

export const RULE_TYPES = [
  { value: "namespace", label: "Namespace" },
  { value: "wildcard", label: "Wildcard" },
  { value: "domain", label: "Domain" },
  { value: "subnet", label: "IPv4 subnet" },
  { value: "subnet6", label: "IPv6 subnet" },
];

export type Interfaces = {
  interfaces: {
    id: string;
    name?: string;
  }[];
};
