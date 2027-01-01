// What this browser keeps: one record for each connection, with a key that the
// browser uses and never shows, to this page either.

const opened = new Promise((ok, no) => {
  const req = indexedDB.open("factor", 1);
  req.onupgradeneeded = () => req.result.createObjectStore("connections", { keyPath: "tag" });
  req.onsuccess = () => ok(req.result);
  req.onerror = () => no(req.error);
});

async function records(mode, run) {
  const tx = (await opened).transaction("connections", mode);
  const req = run(tx.objectStore("connections"));
  return new Promise((ok, no) => {
    tx.oncomplete = () => ok(req.result);
    tx.onerror = tx.onabort = () => no(tx.error);
  });
}

const all = async () => (await records("readonly", (s) => s.getAll())).sort((a, b) => a.since - b.since);
const add = (rec) => records("readwrite", (s) => s.put(rec));
// save keeps where a connection got to, unless another tab has given it up since.
const save = (rec) => records("readwrite", (s) => {
  const here = s.count(rec.tag);
  here.onsuccess = () => here.result && s.put(rec);
  return here;
});
const forget = (rec) => records("readwrite", (s) => s.delete(rec.tag));

// newKeys makes a connection's key, or explains why this browser cannot keep one.
async function newKeys() {
  let keys;
  try {
    keys = await crypto.subtle.generateKey("Ed25519", false, ["sign", "verify"]);
  } catch {
    throw new Error("This browser is too old to connect safely. Open the link in an up-to-date Chrome, Safari or Firefox.");
  }
  if (keys.privateKey.extractable || (await crypto.subtle.exportKey("pkcs8", keys.privateKey).then(() => true, () => false))) {
    throw new Error("This browser would let a page copy the key of the connection. Open the link in Chrome, Safari or Firefox.");
  }
  return keys;
}
