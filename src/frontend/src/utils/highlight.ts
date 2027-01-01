export type TextPart = { text: string; matched: boolean };

/** Splits a text around the matches of a normalized query; undefined without a match. */
export function highlightParts(text: string, query: string): TextPart[] | undefined {
  if (!query) return undefined;
  const haystack = text.toLowerCase();
  const parts: TextPart[] = [];
  let cursor = 0;
  let match = haystack.indexOf(query);
  while (match !== -1) {
    const end = match + query.length;
    if (match > cursor) parts.push({ text: text.slice(cursor, match), matched: false });
    parts.push({ text: text.slice(match, end), matched: true });
    cursor = end;
    match = haystack.indexOf(query, cursor);
  }
  if (!parts.length) return undefined;
  if (cursor < text.length) parts.push({ text: text.slice(cursor), matched: false });
  return parts;
}
