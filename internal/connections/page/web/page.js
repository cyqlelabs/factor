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

let current; // the connection in use: {rec, line, knock}, line being a promise of it
let turn = 0; // which view is up: what an old one was waiting for is dropped
let waiting = null; // the connection whose news the view is waiting for

// The request being read, kept for as long as it has not been sent.
const draft = () => JSON.parse(sessionStorage.getItem("draft") ?? "null");
const dropDraft = () => sessionStorage.removeItem("draft");

// ---- drawing: text goes in as text, never as HTML ----

function el(tag, props, ...inside) {
  const node = Object.assign(document.createElement(tag), props);
  node.append(...inside.filter((n) => n !== null && n !== undefined));
  return node;
}

function show(title, ...inside) {
  main.replaceChildren(el("h1", {}, title), ...inside.filter(Boolean));
  waiting = null;
  fromTop = false;
  heading.disconnect();
  scrollTo(0, 0);
  arm();
  return ++turn;
}

const p = (text, className = "") => el("p", { className }, text);
// What is sent is what quote shows, so the browser is told not to translate it.
const quote = (text) => el("div", { className: "text", dir: "auto", translate: false }, text);
const problem = (text) => el("p", { className: "problem", role: "alert" }, clean(text).text);

// A button that sends something does nothing for a second after the page appears, is
// gone back to, changes, is tapped or is typed on, so that a tap or a key meant for
// something else sends nothing.
const ARMING = 1000;
let ready = Infinity; // when the buttons last came to listen
let timer;

function arm() {
  clearTimeout(timer);
  for (const b of sending()) {
    b.disabled = true;
    b.classList.remove("arming");
    void b.offsetWidth; // starts the animation over
    b.classList.add("arming");
  }
  ready = Infinity;
  timer = setTimeout(() => {
    timer = undefined;
    fromTop ? enable() : heading.observe(main.firstElementChild);
  }, ARMING);
}
for (const event of ["focus", "pageshow", "resize"]) addEventListener(event, arm);
// A busy phone hands over its taps late, so what counts is when one was made.
for (const event of ["pointerdown", "keydown"]) addEventListener(event, (e) => e.timeStamp < ready && arm(), true);

const sending = () => main.querySelectorAll("button.send");
const enable = () => {
  ready = performance.now();
  sending().forEach((b) => (b.disabled = b.dataset.blocked === "yes"));
};

// Nor does it before the top of the view has been in sight: a link can have the browser
// open it further down, past what it asks for.
let fromTop = false;
const heading = new IntersectionObserver((entries) => {
  main.querySelector(".unread")?.remove();
  if (!entries.at(-1).isIntersecting) {
    sending()[0]?.after(p("Scroll up and read it from the top first.", "unread"));
    return;
  }
  fromTop = true;
  heading.disconnect();
  if (!timer) enable();
});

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

function copyButton(label, text, className) {
  return button(label, async (b) => {
    await navigator.clipboard.writeText(text);
    b.textContent = "Copied";
    setTimeout(() => (b.textContent = label), 2000);
  }, className);
}

const day = (ms) => new Date(ms).toLocaleDateString(undefined, { day: "numeric", month: "long", year: "numeric" });

// called and app are the names of a connection's two ends once the user has said that the
// Factor is theirs. Until then whoever wrote the link may have chosen both, and a name can
// say anything, another number to type included.
const called = (rec) => (rec.number ? "Your Factor" : rec.factor.name);
const app = (rec) => (rec.number ? "the app" : rec.name);

// another tells a Factor from the ones that were here before it, gone or not. Names prove
// nothing, and can be made to look alike in many ways.
async function another(rec) {
  const known = await factors();
  const since = known.find((f) => f.key === rec.factor.key)?.since;
  const before = known.filter((f) => f.since < since).sort((a, b) => a.since - b.since);
  const same = (name) => name.normalize("NFKC").toLowerCase();
  const twin = before.find((f) => same(f.name) === same(rec.factor.name));
  if (twin) return problem(`This is not the ${rec.factor.name} you connected on ${day(twin.since)}. It is another Factor with the same name.`);
  const others = new Intl.ListFormat("en", { type: "disjunction" }).format(new Set(before.map((f) => f.name)));
  return others ? p(`This is not ${others}, which you connected before, but another Factor.`) : null;
}

const may = (rec) => p(`It ${rec.access}, until ${day(rec.until)}.`);

const left = (hidden, what) =>
  hidden ? problem(`Left out ${hidden} hidden ${hidden === 1 ? "character" : "characters"} that ${what} had and you could not have seen.`) : null;

// who says whose access a request uses.
async function who(rec) {
  return [
    await another(rec),
    el("p", { className: "who" }, "To ", el("strong", { translate: false }, rec.factor.name), ", as ",
      el("strong", { translate: false }, rec.name), rec.access ? `, who ${rec.access}.` : "."),
    p(`Connected on ${day(rec.since)}` + (rec.until ? `, until ${day(rec.until)}.` : "."), "small"),
  ];
}

// ---- the line to a Factor ----

// What one tab gives up is given up in all.
const tabs = new BroadcastChannel("factor");
tabs.onmessage = ({ data: { tag } }) => {
  if (draft()?.tag === tag) dropDraft();
  if (current?.rec.tag !== tag) return;
  const { rec } = current;
  hangUp();
  current = undefined;
  over(rec);
};

// hangUp closes the line, and lets go of a code whose number somebody else waits for now.
function hangUp() {
  const { line, knock } = current ?? {};
  if (current) current.line = current.knock = null;
  line?.then((l) => l.close(), () => {});
  knock?.close();
}

// lineTo is the one line to a Factor, for whoever asks while it is being opened too.
function lineTo(rec) {
  if (current?.rec.tag !== rec.tag) {
    hangUp();
    current = {};
  }
  current.rec = rec;
  current.line ??= client.then(({ open }) => open(rec.keys, rec.factor));
  return current.line;
}

// learn asks the Factor what this connection may do, which is also how it finds out
// that it has been let in, or that it is let in no longer.
async function learn(rec) {
  const pass = await (await lineTo(rec)).pass();
  await save(rec, { access: label(pass.access, 400), until: pass.until });
}

const sleep = (ms) => new Promise((ok) => setTimeout(ok, ms));

// inFront waits until somebody is looking at the page.
const inFront = async () => {
  while (document.hidden) await sleep(500);
};

// drop lets a connection go here, with what was still to be sent over it.
async function drop(rec) {
  hangUp();
  current = undefined;
  await forget(rec);
  if (draft()?.tag === rec.tag) dropDraft();
  tabs.postMessage({ tag: rec.tag });
}

// gone is a connection its Factor takes no longer. A key that was let go never comes back.
async function gone(rec) {
  await drop(rec);
  over(rec);
}

// over says so without saying who ended it: another tab may have, and this one hears it
// from that tab or from the Factor, whichever is first.
function over(rec) {
  show(`${called(rec)} no longer lets ${app(rec)} in`,
    p("To connect again, ask your Factor for a new code."), button("See your connections", home));
}

// A phone stops a page that is not in front, and the connection with it.
let since = 0;
document.addEventListener("visibilitychange", () => {
  arm();
  if (document.hidden) {
    since = performance.now();
  } else if (performance.now() - since > 15000) {
    hangUp();
    if (waiting) resume(waiting);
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
  const others = await Promise.all(list.map((rec) => (rec.number ? null : another(rec))));
  const view = show(list.length ? "Your connections" : "Connect an app to your Factor",
    typeof note === "string" ? problem(note) : null,
    ...list.map((rec, i) => el("section", {},
      el("h2", {}, rec.number ? "An app, not connected yet" : `${rec.factor.name}, as ${rec.name}`),
      others[i],
      rec.number ? p("Waiting for you to type its number.") : may(rec),
      el("div", { className: "row" },
        rec.number ? button("Show the number", () => awaitNumber(rec)) : button("Write a request", () => compose(rec)),
        rec.request ? button("Last request", () => follow(rec)) : null,
        rec.number ? null : copyButton("Copy the note for its app", howTo(rec.tag, rec.factor.name), "quiet"),
        button("Disconnect", (b) => disconnect(rec, b), "quiet")))),
    el("section", {},
      list.length ? el("h2", {}, "Connect another app") : null,
      p("Say “let an app connect” to your Factor, and type the code it gives you."),
      connectForm({ tag: newTag(), code: "", name: "" })));
  look(list.filter((rec) => !rec.number), view);
}

// look finds out which connections have ended, so that what was asked and answered over
// them does not stay here.
async function look(list, view) {
  for (const rec of list) {
    await learn(rec).catch((err) => err.kind === "gone" && view === turn && gone(rec));
    if (view !== turn) return;
  }
}

function connectForm(link) {
  const name = el("input", { value: link.name, maxLength: 40, autocomplete: "off", placeholder: "Claude" });
  const code = el("input", { value: link.code, inputMode: "numeric", autocomplete: "off", placeholder: "47-3829-1506" });
  return el("div", { className: "form" },
    el("label", {}, "The app", name),
    el("label", {}, "The code", code),
    // The tag goes with the code it came with: whoever wrote the link knows it.
    sendButton("Connect", () => connect(code.value === link.code ? link.tag : newTag(), code.value, label(name.value) || "An app")));
}

async function connect(tag, code, name) {
  const keys = await newKeys();
  const { enter } = await client;
  navigator.storage?.persist?.();
  const knock = await enter(rendezvous, code, name, keys);
  const factor = { ...knock.factor, name: label(knock.factor.name) || "Your Factor" };
  const rec = { tag, name, keys, factor, number: knock.number, since: Date.now() };
  await add(rec);
  hangUp();
  const mine = (current = { rec, knock });
  const view = awaiting(rec);
  try {
    const line = await knock.wait();
    if (mine.knock !== knock) return line.close();
    Object.assign(mine, { line: Promise.resolve(line), knock: null });
  } catch (err) {
    if (mine.knock !== knock || view !== turn) return;
    if (err.kind !== "refused") return awaitNumber(rec);
    await forget(rec);
    show("Your Factor did not let the app in", p("The number it was given was another one, or nobody typed it in time."),
      p("To try again, ask your Factor for a new code."), button("Start again", home));
    return;
  }
  return letIn(rec, view);
}

const number = (rec) => el("p", { className: "number" }, rec.number);

function awaiting(rec) {
  const view = show("Type this number into your Factor", number(rec),
    p("Type this one and no other, in the chat where you got the code. Then come back to this page."),
    p("Waiting for your Factor…", "small"));
  waiting = rec;
  return view;
}

// awaitNumber waits for a number shown before this page was left or closed.
function awaitNumber(rec) {
  hangUp();
  return letIn(rec, awaiting(rec));
}

// letIn asks the Factor until it answers, which it does once it has let this agent in.
async function letIn(rec, view) {
  while (view === turn) {
    try {
      await inFront();
      if (view !== turn) return;
      await learn(rec);
      return view === turn && isItYours(rec);
    } catch (err) {
      if (view !== turn) return;
      if (err.kind === "gone") return gone(rec);
      // Only the Factor knows whether it let this one in, so the key stays.
      if (Date.now() - rec.since > 10 * 60 * 1000) {
        return show("Your Factor does not answer",
          p("Its computer may be off or asleep. Or nobody typed the number in the ten minutes a code lasts: then ask your Factor for a new one."),
          button("Try again", () => awaitNumber(rec)),
          button("Forget this connection", () => drop(rec).then(home), "quiet"));
      }
    }
    await sleep(2000);
  }
}

// isItYours asks for the one thing that only the user can tell. Any Factor can let this
// browser in, and the link may have led to somebody else's: then the user's own has not
// taken the number.
function isItYours(rec) {
  show("Did your Factor take this number?", number(rec),
    p(`Look at the chat where you typed it. If it took this number, your Factor says there that the app is connected.`),
    p("If it did not, or never asked for a number, the link led to somebody else's Factor."),
    sendButton("Yes, it took it", async () => {
      await Promise.all([save(rec, { number: undefined }), trust(rec)]);
      connected(rec);
    }),
    button("No, it did not", async () => {
      await lineTo(rec).then((line) => line.leave()).catch(() => {});
      await drop(rec);
      show("The app is not connected", p("Ask your own Factor for a new code, and use no code or link that came from anywhere else."), button("Start again", home));
    }));
}

async function connected(rec) {
  show(`${rec.name} is connected to ${rec.factor.name}`, await another(rec), may(rec),
    p(`Go back to ${rec.name}, paste it this note, and ask for something from your Factor.`),
    copyButton(`Copy the note for ${rec.name}`, howTo(rec.tag, rec.factor.name), "main"),
    button("Write a request here", () => compose(rec), "quiet"));
}

function compose(rec, text = "") {
  const box = el("textarea", { value: text, rows: 6, dir: "auto", translate: false });
  box.setAttribute("aria-label", "Your request");
  show(`Ask ${rec.factor.name}`, box, button("Read it over", () => ask(rec, clean(box.value)), "main"));
  box.focus();
}

// order shows a text in the order it is sent in, where that need not be the one seen.
const order = (text) => mixed(text)
  ? el("div", {}, problem("This is written from left to right in one place and from right to left in another, so it may be sent in another order than you read it in."),
    el("details", {}, el("summary", {}, "Show the order it is sent in"), el("div", { className: "text sent", translate: false }, text)))
  : null;

// sent tells of a request that it left before: the same link may be tapped again, if only
// to look for the answer.
function sent(rec, text) {
  const last = rec.request?.text === text;
  if (!last && rec.unsure !== text) return null;
  return problem(`${last ? "You sent this already" : "This may have been sent already"}. Sending it again could do it twice.`);
}

// ask shows a request as it will be sent, and sends what it shows.
async function ask(rec, { text, hidden }) {
  if (rec.number) return awaitNumber(rec);
  if (!text) return compose(rec);
  sessionStorage.setItem("draft", JSON.stringify({ tag: rec.tag, text, hidden }));
  const shown = quote(text);
  const before = sent(rec, text);
  const busy = ["working", "asking"].includes(rec.request?.state);
  const send = sendButton("Send", () => submit(rec, shown.textContent));
  if (busy) send.dataset.blocked = "yes";
  const view = show(`Send this to ${rec.factor.name}?`, shown,
    left(hidden, "the link"),
    order(text),
    before,
    ...(await who(rec)),
    busy ? problem("Your last request is not finished. This one can go after it.") : null,
    send,
    busy || rec.request?.text === text ? button("Go to the last request", () => follow(rec)) : null,
    button("Change it", () => compose(rec, text), "quiet"));
  const { access } = rec;
  try {
    await learn(rec);
    if (view === turn && rec.access !== access) ask(rec, { text, hidden });
  } catch (err) {
    if (err.kind === "gone" && view === turn) gone(rec);
  }
}

const HOUR = 3600 * 1000;

// told is what a Factor says of a request, with nothing in it that cannot be seen.
function told(r) {
  const { text, hidden } = clean(r.text);
  return { id: r.id, chat: r.chat, state: r.state, reply: text, hidden, options: r.options.map((o) => clean(o).text), question: r.question };
}

async function submit(rec, text) {
  const last = rec.request;
  const { unsure } = rec;
  const request = { text, chat: last && Date.now() - last.at < HOUR ? last.chat : "", at: Date.now() };
  // By the time it is answered, another request may be waiting to be sent.
  const keep = (r) => save(rec, { request: Object.assign(request, told(r)), unsure: undefined })
    .then(() => draft()?.text === text && dropDraft());
  let view = show(`Sending to ${rec.factor.name}…`, quote(text));
  try {
    const line = await lineTo(rec);
    if (view !== turn) return; // taken back while the page was still loading
    // From here on it may arrive, whatever becomes of this page.
    await save(rec, { unsure: text });
    await keep(await line.ask(text, request.chat, (r) => {
      if (view === turn) view = (keep(r), working(Object.assign(rec, { request })));
    }));
  } catch (err) {
    if (!err.unsure && !request.id) await save(rec, { unsure });
    if (view !== turn) return;
    if (err.kind === "gone") return gone(rec);
    if (request.id) return follow(rec);
    const again = err.unsure ? "Sending it again could do it twice." : "It was not sent.";
    show(err.unsure ? "That may not have gone through" : "That did not go through",
      problem(`${err.message}. ${again}`), quote(text), button("Back to the request", () => ask(rec, clean(text))));
    return;
  }
  if (view === turn) settled(rec);
}

function working(rec, trouble) {
  const view = show(`${rec.factor.name} is working on it`, quote(rec.request.text), trouble ? problem(trouble) : null,
    p("You can leave this page. The answer is here when you open it again."),
    button("Stop the request", () => stop(rec), "quiet"));
  waiting = rec;
  return view;
}

async function stop(rec) {
  await settle(rec, (line) => line.cancel(rec.request.id));
  settled(rec);
}

// settle runs one step of a request and keeps where it got to.
async function settle(rec, step) {
  const r = await step(await lineTo(rec));
  await save(rec, { request: Object.assign(rec.request, told(r), { at: Date.now() }) });
}

// follow waits for a request sent before, asking while its page is in front.
async function follow(rec, trouble) {
  if (rec.request.state !== "working") {
    settled(rec);
    return look([rec], turn);
  }
  let view = working(rec, trouble);
  while (view === turn) {
    try {
      await inFront();
      if (view !== turn) return;
      await settle(rec, (line) => line.collect(rec.request.id));
      return view === turn && settled(rec);
    } catch (err) {
      if (view !== turn) return;
      if (err.kind === "gone") return gone(rec);
      if (!["away", "offline", "later", "stopped"].includes(err.kind)) {
        await save(rec, { request: Object.assign(rec.request, { state: "failed", reply: clean(err.message).text }) });
        return settled(rec);
      }
      if (err.kind !== "stopped") view = working(rec, `${err.message}. Trying again…`);
    }
    await sleep(3000);
  }
}

function settled(rec) {
  const { state, reply, hidden, options, text, question } = rec.request;
  const unsent = draft();
  const next = unsent?.tag === rec.tag
    ? button("Go to your new request", () => ask(rec, unsent))
    : button("Ask something else", () => compose(rec), "quiet");
  if (state === "working") return follow(rec);
  if (state === "asking") {
    const box = el("textarea", { rows: 3, dir: "auto", translate: false });
    box.setAttribute("aria-label", "Your answer");
    const say = async (answer) => {
      if (!answer) return;
      rec.request.state = "working";
      const view = working(rec);
      try {
        await settle(rec, (line) => line.answer(question, answer));
      } catch (err) {
        if (view !== turn) return;
        // It may have arrived, and brought up another question: only the Factor knows.
        return err.kind === "gone" ? gone(rec) : follow(rec, `${err.message}. Checking whether your answer arrived…`);
      }
      if (view === turn) settled(rec);
    };
    show(`${rec.factor.name} has a question`, quote(reply), left(hidden, "the question"),
      ...options.map((o) => sendButton(o, () => say(o))), box, sendButton("Send this answer", () => say(clean(box.value).text)),
      p("It waits 15 minutes for an answer.", "small"), button("Stop the request", () => stop(rec), "quiet"));
    return;
  }
  const title = { answered: `${rec.factor.name} answered`, cancelled: "You stopped this request" }[state] ?? `${rec.factor.name} could not do it`;
  show(title, reply ? quote(reply) : null, left(hidden, "the answer"),
    state === "cancelled" ? null : copyButton(`Copy for ${rec.name}`, `${reply}\n\n${howTo(rec.tag, rec.factor.name)}`, "main"),
    next, el("details", {}, el("summary", {}, "What was asked"), quote(text)));
}

async function disconnect(rec, b) {
  if (b.dataset.sure !== "yes") {
    b.dataset.sure = "yes";
    b.textContent = `Disconnect ${app(rec)}? Press again`;
    return;
  }
  let note;
  try {
    await (await lineTo(rec)).leave();
  } catch (err) {
    if (err.kind !== "gone") {
      note = "The key is deleted from this browser, but " + (rec.number
        ? "your Factor could not be told. If it says that the app is connected, disconnect it there as well."
        : `${rec.factor.name} could not be told. Say “Disconnect ${rec.name}” to it as well.`);
    }
  }
  await drop(rec);
  home(note);
}

// ---- opening ----

async function route() {
  const link = readLink(location.hash);
  const given = location.hash.length > 1;
  // Out of the address bar, so that it is not in a screenshot or a bookmark. The
  // browser's history may keep the address it was given.
  history.replaceState(null, "", location.pathname);
  const list = await all();
  const rec = link && list.find((r) => r.tag === link.tag);
  if (link?.code && !rec) {
    show("Connect an app to your Factor?",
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
  const unsent = draft();
  const from = unsent && list.find((r) => r.tag === unsent.tag);
  if (from) return ask(from, unsent);
  const open = list.find((r) => r.number || ["working", "asking"].includes(r.request?.state));
  return open ? resume(open) : home();
}

if (window.top === window.self) {
  document.querySelector("header a").addEventListener("click", (e) => {
    e.preventDefault();
    dropDraft();
    home();
  });
  addEventListener("hashchange", () => location.hash.length > 1 && route());
  route().catch((err) => show("This browser cannot keep a connection", p(`It blocks the storage a connection needs (${err.message}). A private window often does: open the link in an ordinary one.`)));
} else {
  main.replaceChildren(p("This page does not run inside another one."));
}
