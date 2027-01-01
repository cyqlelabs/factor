const script = document.currentScript.dataset;
const rendezvous = script.rendezvous || location.origin.replace(/^http/, "ws");
const main = document.querySelector("main");

// The client is most of the page, so it loads behind what there is to read.
const client = new Promise((ok, no) => {
  globalThis.clientReady = ok;
  const go = new Go();
  WebAssembly.instantiateStreaming(fetch(script.client, { integrity: script.integrity }), go.importObject)
    .then(({ instance }) => go.run(instance))
    .catch(() => no(new Error("The page did not finish loading. Check your network and open the link again.")));
});
client.catch(() => {});

let current; // the connection in use: {rec, line}
let draft = null; // a request that came in while another was running
let turn = 0; // which view is up: what an old one was waiting for is dropped

// ---- drawing: text goes in as text, never as HTML ----

function el(tag, props, ...inside) {
  const node = Object.assign(document.createElement(tag), props);
  node.append(...inside.filter((n) => n !== null && n !== undefined));
  return node;
}

function show(title, ...inside) {
  main.replaceChildren(el("h1", {}, title), ...inside.filter(Boolean));
  arm();
  return ++turn;
}

const p = (text, className = "") => el("p", { className }, text);
const quote = (text) => el("div", { className: "text", dir: "auto" }, text);
const problem = (text) => el("p", { className: "problem", role: "alert" }, text);

// A button that sends something does nothing for a second after the page appears, is
// gone back to or changes, so that a tap meant for something else sends nothing.
const ARMING = 1000;
let ready = Infinity;
let timer;

function arm() {
  clearTimeout(timer);
  const sending = main.querySelectorAll("button.send");
  for (const b of sending) {
    b.disabled = true;
    b.classList.remove("arming");
    void b.offsetWidth; // starts the animation over
    b.classList.add("arming");
  }
  ready = performance.now() + ARMING;
  timer = setTimeout(() => sending.forEach((b) => (b.disabled = b.dataset.blocked === "yes")), ARMING);
}
for (const event of ["focus", "pageshow", "resize"]) addEventListener(event, arm);

function button(label, act, className = "") {
  const b = el("button", { type: "button", className }, label);
  b.addEventListener("click", async (e) => {
    if (className.includes("send") && (!e.isTrusted || document.hidden || performance.now() < ready)) return;
    b.disabled = true;
    try {
      await act(b);
    } catch (err) {
      b.after(problem(err.message));
    } finally {
      b.disabled = false;
    }
  });
  return b;
}

const sendButton = (label, act) => button(label, act, "send");

function copyButton(label, text) {
  return button(label, async (b) => {
    await navigator.clipboard.writeText(text);
    b.textContent = "Copied";
    setTimeout(() => (b.textContent = label), 2000);
  });
}

const day = (ms) => new Date(ms).toLocaleDateString(undefined, { day: "numeric", month: "long", year: "numeric" });

// lookalike calls out a Factor that goes by the name of one already here, for as long
// as both are. Names prove nothing.
async function lookalike(rec) {
  const named = (r) => r.factor.name.normalize("NFKC").toLowerCase();
  const first = (await all()).find((r) => r.factor.key !== rec.factor.key && named(r) === named(rec) && r.since < rec.since);
  return first ? problem(`This is not the ${rec.factor.name} you connected on ${day(first.since)}. It is another Factor with the same name.`) : null;
}

const may = (rec) => p(`It ${rec.access}, until ${day(rec.until)}.`);

// who says whose access a request uses.
async function who(rec) {
  return [
    el("p", { className: "who" }, "To ", el("strong", {}, rec.factor.name), ", as ", el("strong", {}, rec.name),
      rec.access ? `, who ${rec.access}.` : "."),
    p(`Connected on ${day(rec.since)}` + (rec.until ? `, until ${day(rec.until)}.` : "."), "small"),
    await lookalike(rec),
  ];
}

// ---- the line to a Factor ----

// Two tabs on one connection would take it from each other: the last one opened has it.
const tabs = new BroadcastChannel("factor");
tabs.onmessage = (e) => {
  if (current?.rec.tag === e.data) hangUp();
};

function hangUp() {
  current?.line?.close();
  if (current) current.line = null;
}

async function lineTo(rec) {
  if (current?.rec.tag !== rec.tag) {
    hangUp();
    current = { rec };
  }
  current.rec = rec;
  if (!current.line) {
    const { open } = await client;
    current.line ??= await open(rec.keys, rec.factor);
    tabs.postMessage(rec.tag);
  }
  return current.line;
}

// learn asks the Factor what this connection may do, which is also how it finds out
// that it has been let in.
async function learn(rec) {
  const pass = await (await lineTo(rec)).pass();
  Object.assign(rec, { access: pass.access, until: pass.until, number: undefined });
  await save(rec);
}

const sleep = (ms) => new Promise((ok) => setTimeout(ok, ms));

// gone drops a connection its Factor ended. A key that was let go never comes back.
async function gone(rec) {
  hangUp();
  await forget(rec);
  show(`${rec.factor.name} disconnected ${rec.name}`,
    p("To connect again, ask your Factor for a new code."), button("See your connections", home));
}

// A phone stops a page that is not in front, and the connection with it.
let left = 0;
document.addEventListener("visibilitychange", () => {
  arm();
  if (document.hidden) {
    left = performance.now();
  } else if (current && performance.now() - left > 15000) {
    hangUp();
    resume(current.rec);
  }
});

// resume picks a connection up where it was left.
async function resume(rec) {
  if (rec.number) return awaitNumber(rec);
  if (rec.request) return follow(rec);
}

// ---- views ----

async function home(note) {
  const list = await all();
  show(list.length ? "Your connections" : "Connect an app to your Factor",
    typeof note === "string" ? problem(note) : null,
    ...list.map((rec) => el("section", {},
      el("h2", {}, `${rec.factor.name}, as ${rec.name}`),
      rec.number ? p("Waiting for you to type its number.") : may(rec),
      el("div", { className: "row" },
        rec.number ? button("Show the number", () => awaitNumber(rec)) : button("Write a request", () => compose(rec)),
        rec.request ? button("Last request", () => follow(rec)) : null,
        rec.number ? null : copyButton("Copy the note for its app", howTo(rec.tag, rec.factor.name)),
        button("Disconnect", (b) => disconnect(rec, b), "quiet")))),
    el("section", {},
      list.length ? el("h2", {}, "Connect another app") : null,
      p("Say “let an app connect” to your Factor, and type the code it gives you."),
      connectForm({ tag: newTag(), code: "", name: "" })));
}

function connectForm(link) {
  const name = el("input", { value: link.name, maxLength: 40, autocomplete: "off", placeholder: "Claude" });
  const code = el("input", { value: link.code, inputMode: "numeric", autocomplete: "off", placeholder: "47-3829-1506" });
  return el("div", { className: "form" },
    el("label", {}, "The app", name),
    el("label", {}, "The code", code),
    sendButton("Connect", () => connect(link.tag, code.value, clean(name.value).text || "An app")));
}

async function connect(tag, code, name) {
  const keys = await newKeys();
  const { enter } = await client;
  navigator.storage?.persist?.();
  const knock = await enter(rendezvous, code, name, keys);
  const rec = { tag, name, keys, factor: knock.factor, number: knock.number, since: Date.now() };
  await save(rec);
  hangUp();
  current = { rec, line: null };
  const view = await numberView(rec);
  try {
    const line = await knock.wait();
    if (view !== turn) return line.close();
    current.line = line;
    await learn(rec);
    connected(rec);
  } catch (err) {
    if (view !== turn) return;
    await forget(rec);
    show(`${rec.factor.name} did not let ${name} in`, p(err.message), p("To try again, ask your Factor for a new code."), button("Start again", home));
  }
}

async function numberView(rec) {
  return show("Type this number into your Factor",
    el("p", { className: "number" }, rec.number),
    p(`${rec.factor.name} asks for it in the chat where you got the code. Then come back to this page.`));
}

// awaitNumber waits for a number shown before this page was left or closed.
async function awaitNumber(rec) {
  const view = await numberView(rec);
  while (view === turn && !document.hidden) {
    try {
      await learn(rec);
      return view === turn && connected(rec);
    } catch (err) {
      if (err.kind === "gone") return view === turn && gone(rec);
      if (Date.now() - rec.since > 10 * 60 * 1000) {
        await forget(rec);
        return view === turn && show(`${rec.factor.name} did not let ${rec.name} in`,
          p("A code lasts ten minutes, and this one is over. Ask your Factor for a new one."), button("Start again", home));
      }
    }
    await sleep(2000);
  }
}

async function connected(rec) {
  show(`${rec.name} is connected to ${rec.factor.name}`, may(rec), await lookalike(rec),
    p(`Go back to ${rec.name}, paste it this note, and ask for something from your Factor.`),
    copyButton(`Copy the note for ${rec.name}`, howTo(rec.tag, rec.factor.name)),
    button("Write a request here", () => compose(rec), "quiet"));
}

function compose(rec, text = "") {
  const box = el("textarea", { value: text, rows: 6, dir: "auto" });
  box.setAttribute("aria-label", "Your request");
  show(`Ask ${rec.factor.name}`, box, button("Read it over", () => ask(rec, clean(box.value))));
  box.focus();
}

// ask shows a request as it will be sent, and sends what it shows.
async function ask(rec, { text, hidden }) {
  if (!text) return compose(rec);
  sessionStorage.setItem("draft", JSON.stringify({ tag: rec.tag, text, hidden }));
  const shown = quote(text);
  const busy = ["working", "asking"].includes(rec.request?.state);
  const send = sendButton("Send", () => submit(rec, shown.textContent));
  if (busy) send.dataset.blocked = "yes";
  const view = show(`Send this to ${rec.factor.name}?`, shown,
    hidden ? problem(`Left out ${hidden} hidden ${hidden === 1 ? "character" : "characters"} that the link had and you could not have seen.`) : null,
    ...(await who(rec)),
    busy ? problem("Your last request is not finished. This one can go after it.") : null,
    send,
    busy ? button("Go to the last request", () => { draft = { text, hidden }; follow(rec); }) : null,
    button("Change it", () => compose(rec, text), "quiet"));
  const before = rec.access;
  try {
    await learn(rec);
    if (view === turn && rec.access !== before) ask(rec, { text, hidden });
  } catch (err) {
    if (err.kind === "gone" && view === turn) gone(rec);
  }
}

const HOUR = 3600 * 1000;

async function submit(rec, text) {
  const line = await lineTo(rec);
  const last = rec.request;
  const request = { text, chat: last && Date.now() - last.at < HOUR ? last.chat : "", state: "working", reply: "", options: [], at: Date.now() };
  const keep = (r) => {
    Object.assign(request, { id: r.id, chat: r.chat, state: r.state, reply: r.text, options: r.options });
    rec.request = request;
    sessionStorage.removeItem("draft");
    return save(rec);
  };
  draft = null;
  let view = show(`Sending to ${rec.factor.name}…`, quote(text));
  try {
    await keep(await line.ask(text, request.chat, (r) => {
      if (view === turn) view = (keep(r), working(Object.assign(rec, { request })));
    }));
  } catch (err) {
    if (view !== turn) return;
    if (err.kind === "gone") return gone(rec);
    if (request.id) return follow(rec);
    const sent = ["away", "offline"].includes(err.kind) ? "It was not sent." : `${rec.factor.name} did not say whether it got this. Sending it again could do it twice.`;
    show("That did not go through", problem(`${err.message}. ${sent}`), quote(text), button("Back to the request", () => ask(rec, clean(text))));
    return;
  }
  if (view === turn) settled(rec);
}

function working(rec, trouble) {
  return show(`${rec.factor.name} is working on it`, quote(rec.request.text), trouble ? problem(trouble) : null,
    p("You can leave this page. The answer is here when you open it again."),
    button("Stop the request", () => stop(rec), "quiet"));
}

async function stop(rec) {
  await settle(rec, (line) => line.cancel(rec.request.id));
  settled(rec);
}

// settle runs one step of a request and keeps where it got to.
async function settle(rec, step) {
  const r = await step(await lineTo(rec));
  Object.assign(rec.request, { chat: r.chat, state: r.state, reply: r.text, options: r.options, at: Date.now() });
  await save(rec);
}

// follow waits for a request sent before, for as long as its page is in front.
async function follow(rec) {
  if (rec.request.state !== "working") return settled(rec);
  let view = working(rec);
  while (view === turn && !document.hidden) {
    try {
      await settle(rec, (line) => line.collect(rec.request.id));
      return view === turn && settled(rec);
    } catch (err) {
      if (view !== turn) return;
      if (err.kind === "gone") return gone(rec);
      if (!["away", "offline", "stopped"].includes(err.kind)) {
        rec.request.state = "failed";
        rec.request.reply = err.message;
        await save(rec);
        return settled(rec);
      }
      if (err.kind !== "stopped") view = working(rec, `${err.message}. Trying again…`);
    }
    await sleep(3000);
  }
}

function settled(rec) {
  const { state, reply, options, text, id } = rec.request;
  const next = draft
    ? button("Go to your new request", () => ask(rec, draft))
    : button("Ask something else", () => compose(rec), "quiet");
  if (state === "working") return follow(rec);
  if (state === "asking") {
    const box = el("textarea", { rows: 3, dir: "auto" });
    box.setAttribute("aria-label", "Your answer");
    const say = async (answer) => {
      if (!answer) return;
      rec.request.state = "working";
      const view = working(rec);
      try {
        await settle(rec, (line) => line.answer(id, answer));
      } catch (err) {
        if (err.kind === "gone") return gone(rec);
        rec.request.state = "asking";
        if (view === turn) settled(rec).append(problem(err.message));
        return;
      }
      if (view === turn) settled(rec);
    };
    show(`${rec.factor.name} has a question`, quote(reply),
      ...options.map((o) => sendButton(o, () => say(o))), box, sendButton("Send this answer", () => say(clean(box.value).text)),
      p("It waits 15 minutes for an answer.", "small"), button("Stop the request", () => stop(rec), "quiet"));
    return main;
  }
  const title = { answered: `${rec.factor.name} answered`, cancelled: "You stopped this request" }[state] ?? `${rec.factor.name} could not do it`;
  show(title, reply ? quote(reply) : null,
    state === "cancelled" ? null : copyButton(`Copy for ${rec.name}`, `${reply}\n\n${howTo(rec.tag, rec.factor.name)}`),
    next, el("details", {}, el("summary", {}, "What was asked"), quote(text)));
  return main;
}

async function disconnect(rec, b) {
  if (b.dataset.sure !== "yes") {
    b.dataset.sure = "yes";
    b.textContent = `Disconnect ${rec.name}? Press again`;
    return;
  }
  let note;
  try {
    await (await lineTo(rec)).leave();
  } catch (err) {
    if (err.kind !== "gone") {
      note = `The key is deleted from this browser, but ${rec.factor.name} could not be told. Say “Disconnect ${rec.name}” to it as well.`;
    }
  }
  hangUp();
  current = undefined;
  await forget(rec);
  home(note);
}

// ---- opening ----

async function route() {
  const link = readLink(location.hash);
  const given = location.hash.length > 1;
  // Out of the address bar, so that it is not in a screenshot, a bookmark or the
  // browser's history.
  history.replaceState(null, "", location.pathname);
  const list = await all();
  const rec = link && list.find((r) => r.tag === link.tag);
  if (link?.code && !rec) {
    show(`Connect ${link.name || "an app"} to your Factor?`,
      p("It will be able to ask your Factor questions. You approve it in Factor, by typing the number you see next."), connectForm(link));
    return;
  }
  if (link?.code) return rec.number ? awaitNumber(rec) : connected(rec);
  if (rec?.number) return awaitNumber(rec);
  if (rec) return ask(rec, link);
  if (link) {
    show("This browser is not connected to that Factor",
      p("The link is for a connection made in another browser, or one that has ended. Open it in the browser you connected with, or ask your Factor for a new code."),
      button("See your connections", home));
    return;
  }
  if (given) return home("That link is not complete. Ask the app to write it again.");
  const kept = JSON.parse(sessionStorage.getItem("draft") ?? "null");
  const from = kept && list.find((r) => r.tag === kept.tag);
  if (from) return ask(from, kept);
  const open = list.find((r) => r.number || ["working", "asking"].includes(r.request?.state));
  return open ? resume(open) : home();
}

if (window.top === window.self) {
  document.querySelector("header a").addEventListener("click", (e) => {
    e.preventDefault();
    sessionStorage.removeItem("draft");
    draft = null;
    home();
  });
  addEventListener("hashchange", () => location.hash.length > 1 && route());
  route().catch((err) => show("This browser cannot keep a connection", p(`It blocks the storage a connection needs (${err.message}). A private window often does: open the link in an ordinary one.`)));
} else {
  main.replaceChildren(p("This page does not run inside another one."));
}
