import assert from "node:assert";
import { it } from "node:test";

import { randomDarkishColor } from "../../src/utils/colors";

it("gives new groups a dark blue, violet or pink", () => {
  const colors = Array.from({ length: 1000 }, randomDarkishColor);
  for (const color of colors) {
    assert.match(color, /^#[0-9a-f]{6}$/);
    const [red, green, blue] = [1, 3, 5].map((i) => parseInt(color.slice(i, i + 2), 16) / 255);
    const lightness = (Math.max(red, green, blue) + Math.min(red, green, blue)) / 2;
    assert(lightness > 0.26 && lightness < 0.41, color);
    assert(blue >= green, color);
  }
  assert(new Set(colors).size > 900);
});
