// What this browser keeps: one record for each connection, with a key that the
// browser uses and never shows, to this page either, and the Factors its user has said
// are theirs. Those stay once a connection has ended, or another Factor could come back
// under the name of one that is gone.

const opened = new Promise((ok, no) => {
  const req = indexedDB.open("factor", 1);
  req.onupgradeneeded = () => {
    req.result.createObjectStore("connections", { keyPath: "tag" });
    req.result.createObjectStore("factors", { keyPath: "key" });
  };
  req.onsuccess = () => ok(req.result);
  req.onerror = () => no(req.error);
});

async function records(mode, run, store = "connections") {
  const tx = (await opened).transaction(store, mode);
  const req = run(tx.objectStore(store));
  return new Promise((ok, no) => {
    tx.oncomplete = () => ok(req.result);
    tx.onerror = tx.onabort = () => no(tx.error);
  });
}

const all = async () => (await records("readonly", (s) => s.getAll())).sort((a, b) => a.since - b.since);
const add = (rec) => records("readwrite", (s) => s.put(rec));
// save keeps what this tab found out about a connection. What another tab did with it
// stays, and a connection that one has given up does not come back.
const save = (rec, news) => {
  Object.assign(rec, news);
  return records("readwrite", (s) => {
    const here = s.get(rec.tag);
    here.onsuccess = () => {
      const kept = here.result;
      if (kept && kept.since === rec.since) s.put(Object.assign(kept, news));
    };
    return here;
  });
};
const forget = (rec) => records("readwrite", (s) => s.delete(rec.tag));

const factors = () => records("readonly", (s) => s.getAll(), "factors");
// trust keeps a Factor as one of the user's own, from the first time they said so.
const trust = ({ factor: { key, name } }) => records("readwrite", (s) => {
  const here = s.count(key);
  here.onsuccess = () => here.result || s.put({ key, name, since: Date.now() });
  return here;
}, "factors");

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
