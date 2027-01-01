import assert from "node:assert";
import { describe, it } from "node:test";

import { highlightParts } from "../../src/utils/highlight";

/** Marks the matched parts with brackets. */
const marked = (text: string, query: string) =>
  highlightParts(text, query)
    ?.map((part) => (part.matched ? `[${part.text}]` : part.text))
    .join("");

describe("Search highlighting", () => {
  it("marks every match and keeps the rest of the text", () => {
    assert.strictEqual(
      marked("My Beta, beta and BETA list", "beta"),
      "My [Beta], [beta] and [BETA] list",
    );
    assert.strictEqual(marked("beta", "beta"), "[beta]");
    assert.strictEqual(marked("aaaa-a", "aa"), "[aa][aa]-a");
  });

  it("gives nothing without a match", () => {
    assert.strictEqual(highlightParts("Alpha", "beta"), undefined);
    assert.strictEqual(highlightParts("Alpha", ""), undefined);
    assert.strictEqual(highlightParts("", "beta"), undefined);
  });
});
