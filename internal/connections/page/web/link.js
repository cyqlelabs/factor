// What a link says, and what may be shown and sent of it.

// readLink reads what follows the # of the page's address: a connection's tag, then
// the request after a slash, or after a dash the code that makes the connection,
// with the app's name after the slash.
function readLink(hash) {
  const m = /^#([a-z0-9]{10})(?:-([\d-]{9,16}))?(?:\/([^]*))?$/.exec(hash);
  if (!m) return null;
  const text = clean(decode(m[3] ?? "")).text;
  return m[2] ? { tag: m[1], code: m[2], name: text } : { tag: m[1], text, hidden: clean(decode(m[3] ?? "")).hidden };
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

// clean leaves only what can be seen, and counts what it took out. Invisible
// characters can carry a request that nobody read: what is shown is what is sent.
function clean(text) {
  let hidden = 0;
  const seen = text
    .replace(/\r\n?|[\u2028\u2029]/g, "\n")
    .replace(/[\p{C}\p{Default_Ignorable_Code_Point}\u2800]/gu, (c) => {
      if (c === "\n" || c === "\t") return c;
      hidden++;
      return "";
    })
    .replace(/\p{Zs}/gu, " ")
    .replace(/\n{4,}/g, "\n\n\n")
    .trim();
  return { text: seen, hidden };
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
