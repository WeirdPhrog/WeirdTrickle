// IDs are local to the list being built. Reserve each one before adding
// the next item, including when a file contains duplicated or missing IDs.
export function randomId() {
  return (1 + Math.floor(Math.random() * 0xffffffff)).toString(16).padStart(8, "0");
}

export function reserveId(used: Set<string>, id = randomId()) {
  while (used.has(id) || id === "00000000") id = randomId();
  used.add(id);
  return id;
}
