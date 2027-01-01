const HUES = [210, 270, 330, 340, 345];

const randomBetween = (min: number, max: number) => min + (max - min) * Math.random();

function hslToHex(h: number, s: number, l: number) {
  const a = s * Math.min(l, 1 - l);
  const channel = (n: number) => {
    const k = (n + h / 30) % 12;
    const value = l - a * Math.max(-1, Math.min(k - 3, 9 - k, 1));
    return Math.round(value * 255)
      .toString(16)
      .padStart(2, "0");
  };
  return `#${channel(0)}${channel(8)}${channel(4)}`;
}

/** A dark blue, violet or pink. */
export function randomDarkishColor(): string {
  const hue = HUES[Math.floor(Math.random() * HUES.length)] + randomBetween(-12, 12);
  return hslToHex(hue, randomBetween(0, 0.75), randomBetween(0.27, 0.4));
}
