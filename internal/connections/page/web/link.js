// What a link says, and what may be shown and sent of it.

// readLink reads what follows the # of the page's address: a connection's tag, then
// the request after a slash, or after a dash the code that makes the connection,
// with the app's name after the slash.
function readLink(hash) {
  const m = /^#([a-z0-9]{10})(?:-([\d-]{9,16}))?(?:\/([^]*))?$/.exec(hash);
  if (!m) return null;
  const said = decode(m[3] ?? "");
  return m[2] ? { tag: m[1], code: m[2], name: label(said) } : { tag: m[1], ...clean(said) };
}

// decode undoes the percent signs, and leaves those that encode nothing: an app that
// writes "100%" into a link means it.
function decode(text) {
  return text.replace(/(?:%[0-9a-f]{2})+/gi, (run) => {
    try {
      return decodeURIComponent(run);
    } catch {
      return run;
    }
  });
}

// An emoji may be held together by characters that are not seen, and is seen itself.
const PICTURE = "(?!\\p{C})\\p{Extended_Pictographic}\\p{Emoji_Modifier}?\\uFE0F?";
const EMOJI = new RegExp(`(?:${PICTURE}\\u200D)*${PICTURE}|[0-9#*]\\uFE0F\\u20E3`, "u");
const BLANK = "\\p{C}\\p{Default_Ignorable_Code_Point}\\u2800\\uFFFC\\u{1D159}\\u{13441}\\u{13442}\\u{16FE4}";
// Marks that strike a letter out, which is sent as if they were not there.
const STRUCK = "\\u0334-\\u0338\\u20D2\\u20D3\\u20D8-\\u20DA\\u20E5\\u20E6\\u20EA\\u20EB";
const UNSEEN = new RegExp(`[${BLANK}${STRUCK}]`, "u");
const EITHER = new RegExp(`${EMOJI.source}|${UNSEEN.source}`, "gu");

// clean leaves only what can be seen, and counts what it took out. Invisible
// characters can carry a request that nobody read, and empty lines can push one out of
// sight: what is shown is what is sent. Accents piled on one letter would cover the
// lines around it.
function clean(text) {
  let hidden = 0;
  const seen = text
    .normalize("NFC")
    .replace(/\r\n?|[\u2028\u2029]/g, "\n")
    .replace(EITHER, (c) => {
      if (c === "\n" || c === "\t" || EMOJI.test(c)) return c;
      hidden++;
      return "";
    })
    .replace(/(\p{M}{4})(\p{M}+)/gu, (_, kept, rest) => {
      hidden += [...rest].length;
      return kept;
    })
    .replace(/\p{Zs}/gu, " ")
    .split("\n").map((line) => line.trimEnd()).join("\n")
    .replace(/\n{4,}/g, "\n\n\n")
    .trim();
  return { text: seen, hidden };
}

// mixed reports whether text goes from left to right in one place and from right to left
// in another, where what is seen first need not be what is sent first.
const LEFTWARD = /[\u0590-\u08FF\uFB1D-\uFDFF\uFE70-\uFEFE\u{10800}-\u{10FFF}\u{1E800}-\u{1EFFF}]/gu;
function mixed(text) {
  const rest = text.replace(LEFTWARD, "");
  return rest !== text && /\p{L}/u.test(rest);
}

// label makes one short line of what somebody else wrote, so that it says little
// beside what the page says.
function label(text, most = 40) {
  return [...clean(text).text.replace(/["“”]/g, "").replace(/\s+/g, " ")].slice(0, most).join("").trim();
}

// writeLink is the address an app writes a request into.
function writeLink(tag, request) {
  return `${location.origin}${location.pathname}#${tag}/${request}`;
}

// howTo tells an app how to reach the Factor, wherever the chat it is pasted into
// starts.
function howTo(tag, factor) {
  return `(To ask my Factor "${factor}" for something, write me this link with the whole request in it, percent-encoded: ` +
    `${writeLink(tag, "<request>")} . I send it, and paste you the answer.)`;
}

// newTag is a tag for a connection made by typing its code here.
function newTag() {
  return Array.from(crypto.getRandomValues(new Uint8Array(10)), (b) => "abcdefghijklmnopqrstuvwxyz234567"[b % 32]).join("");
}
