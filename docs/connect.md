# Connect — let Claude, ChatGPT or Gemini reach your Factor

You are on a flight with only your phone. You tell Claude, "Connect with my
Factor at the office", and give it the code. Factor asks you for the number on
your screen, you type it, and from then on Claude can hand your Factor questions
and work.

No AI provider has to approve anything. The two ends talk
[A2A](https://a2a-protocol.org) to each other, directly where the network
allows it, and encrypted end to end always.

This page is the design and the build plan. The Status column of each
[task](#build-plan) says what is built. It stands on the [swarm](swarm.md),
which is.

## What you do

| You want to | On a computer | On a phone |
|---|---|---|
| Connect an agent | Ask Factor for a code, give it to Claude Code, Codex or any agent with a terminal, and type the number it shows to Factor | Ask Factor for a code, paste its note into the AI app, tap the link the app writes, and type the number you see to Factor |
| Send a request | Ask your agent. It does the rest | Tap the link the app writes, read the request, and press Send |
| Get the answer | Your agent has it | Press Copy and paste it into the chat |

Everything else you say to Factor: "Which agents are connected?", "Claude may
also read the reports folder", "What did Claude do this week?", "Disconnect
Claude".

**Why a phone takes taps.** ChatGPT, Claude and Gemini run on their makers'
servers, and those servers open connections only to addresses the maker allows.
Every AI app can write a link, though, and your phone's browser can open a
connection. So the app writes the request, and your phone delivers it.

## How it fits together

<!-- A PNG, not a mermaid fence: the GitHub mobile app shows mermaid as raw code.
     Source: docs/assets/connect-topology.mmd — rebuild with: make diagrams -->

<p align="center">
  <img src="https://raw.githubusercontent.com/cyqlelabs/factor/main/docs/assets/connect-topology.png" width="784"
       alt="On a phone, Claude, ChatGPT, Gemini or any other AI app writes a link you tap, which opens the Factor page in your phone's browser. On a computer, Claude Code, Codex, Gemini CLI or Qwen Code runs factor ask. The page and the command each speak A2A to your Factor, directly where they can and otherwise through the rendezvous, which relays bytes it cannot read. Inside your Factor, outside agents arrive at a door of their own, apart from the swarm of your own machines.">
</p>

| Layer | What it is | Why |
|---|---|---|
| Protocol | A2A 1.0, as between two Factors | One set of rules for tasks, questions and cancelling |
| Secrecy | Mutual TLS 1.3, with both keys pinned at pairing | Only the two ends can read it, on either path |
| Path | The relay first, then WebRTC straight between the two ends | The relay works wherever the web does; the direct path is faster |
| Client | One small Go package, built as the `factor` command and as a web page | One implementation to get right |

Three decisions shape the rest:

1. **Outside agents get a door of their own.** They join a second swarm, with
   its own key and folder, whose only full member is your Factor. Connecting
   Claude to the office gives it no path to your home box.
2. **Nothing between the page and your Factor can read.** The same holds for the
   command. The key stays on the phone or computer that made it.
3. **No request waits for a direct path.** It leaves through the relay at once.
   The two ends trade addresses inside the encrypted connection, and later
   requests move over if a direct path opens. Where a network blocks it, as on
   some planes, nothing changes for you.

## Connecting

<!-- Source: docs/assets/connect-pairing.mmd — rebuild with: make diagrams -->

<p align="center">
  <img src="https://raw.githubusercontent.com/cyqlelabs/factor/main/docs/assets/connect-pairing.png" width="784"
       alt="Sequence: you ask Factor to let Claude connect and get a note to paste, with the code 47-3829-1506; you paste it into Claude, which answers with a link named Connect to Office; you tap the link and press Connect; the Factor page and your Factor run SPAKE2 through the rendezvous and both work out the number 7120; the page shows 7120; Factor says Claude wants to connect and asks for the number on your screen; you type 7120; Factor admits it as a guest and tells you that Claude is connected; the page asks whether your Factor took 7120, and you press Yes.">
</p>

**The note teaches the app.** It holds the code and a tag for this connection,
and says in two sentences how to write a link to your Factor. Each answer you copy
ends with the same instructions, so a new chat only needs one pasted answer to
carry on.

**The code works once, for ten minutes,** as swarm codes do, and it cannot add a
machine: codes for outside agents use their own mailboxes on the rendezvous, so
each kind is unknown to the other kind of pairing.

**The code is not enough on its own.** You type it into a chat, so the AI
provider sees it, and anyone who sees it can use it first. Factor therefore holds
the agent outside and asks for the number on your screen, without showing it.
Only those four digits, typed in that chat, let the agent in. A "yes" never does,
since you might be answering something else. A wrong number, silence or a restart
means refused, and the code is spent. All of this is code, not a model.

**Nobody can steer the number.** Each end first commits to a random value and
reveals it only once the other has answered, and the number comes from both values,
both keys and the secret they agreed. Somebody in the middle who knows the code
gets one blind guess in 10,000. Without this step they could try keys until the two
numbers matched.

**The page asks you back.** A link can lead to somebody else's Factor, which would
let the page in at once. So the page asks whether your own Factor took the number,
and until you press Yes it shows nothing that the Factor it reached calls itself or
says.

**The name proves nothing.** It is only what the agent calls itself, and Factor
shows it without digits, so a name cannot hint at a number.

**You can keep the code out of the chat** by typing it into the page yourself.

**Access ends the same way every time.** When it expires, when you say
"Disconnect Claude", or when the agent gives it up, Factor refuses that key at
once and then takes it off the roster. A key that was removed never returns, so
coming back takes a new code and a new approval. To keep an agent connected,
extend its access before it ends.

## The link

```
https://go.fctr.app/#k3v9q2m7xd/How%20much%20did%20we%20invoice%20in%20March%3F
                     │          └ the request
                     └ the connection's tag
```

- **Opening a link never sends the request.** Any website or email could hold a link
  like this one, so the page waits for you to press Send. Connecting waits for a
  press too. Opening a link with the tag of a connection you have does ask your Factor
  what that connection may do, so that the page can show it.
- **The page says whose access it uses.** Beside Send it shows the whole request,
  the Factor it is for, the agent and what that agent may do: "To Office, as Claude,
  who may read reports".
- **The tag is a secret of one connection.** It is random, and only the app you gave
  the note to knows it, so a link from another app or site cannot borrow Claude's
  access. An unknown tag is refused.
- **The server behind the page never receives the request,** because a browser keeps
  everything after the `#` to itself. The AI app that wrote the link sees it, and so
  does any link scanner. The page clears it from the address bar on loading, but a
  page cannot delete it from your browser's history.
- **Long requests go by paste.** A link stops being reliable at some length, which
  task 1 measures. Past it, the app writes the request as text, and the page has a
  box for it.

## What a connected agent can do

| Access | What it gets | How you grant it |
|---|---|---|
| **Ask** (the default) | Ask questions, search the web, and use a memory of its own | Approving the connection |
| **Files** | Read the folders you name, and nothing outside them | "Claude may read the reports folder" |
| **Named tools** | The tools you name, one by one | "Claude may also send me messages" |

Some tools no outside agent is ever given: changing settings, installing software,
upgrading, pairing, granting access, adding skills or MCP servers, scheduling
work, writing files, and passing work to another agent. Files are read only through
**Files**.

Some tools reach past these limits, so Factor says how and waits for your yes
before granting one. The browser and desktop control act as you, calls and texts go
out in your name, `web_fetch` and `media` can reach services inside your network, and the
shell reaches everything, your other machines included. A tool from an MCP server
carries a warning too, since Factor cannot tell what it reaches.

| Setting | Default | What it does |
|---|---|---|
| `connections.enabled` | `true` | `false` refuses every outside agent |
| `connections.max_days` | `30` | How long access lasts before you approve it again |
| `connections.daily_usd` | `1` | What one agent's requests may spend in a day; you can set it per agent |
| `connections.redact` | `true` | Replaces private details in everything sent to an outside agent |
| `connections.log_days` | `90` | How long the activity record is kept |
| `connections.direct` | `true` | `false` keeps all traffic on the relay, so no agent learns your Factor's IP address |
| `connections.page` | `https://go.fctr.app` | The page that links open. A company puts its own here. With a relay of your own and no page, only agents with a terminal connect |

The gateway already holds back an edit that loosens a guardrail until you agree
to it. These settings join that list.

## Privacy

| Who | What they can read |
|---|---|
| The AI provider | What its agent asks, and the answers it is given. On a phone you read each answer before you paste it |
| The rendezvous | Which keys talk, when, how much, and from which IP addresses. Never the content. Cloudflare carries `go.fctr.app`, so it learns the same about the page |
| Whoever serves the page, Cloudflare included | Never the content either. But they supply the code that runs in your browser, so a changed page could read it |
| A connected agent | Your Factor's IP address, unless `connections.direct` is off. Nothing about the other agents, except that an older rendezvous shows it their random keys |

The third row is the one to weigh. Two builds of the same version give identical
files, so anyone can check the public page against this repository, and a daily job
does. A company serves its own, from the same program as its own rendezvous:
[Run the meeting point yourself](self-hosting.md) says how.
`factor ask` on a computer involves no page at all.

## What is enforced, and what is not

| Risk | What stops it | Strength |
|---|---|---|
| A stranger uses the code first, or sits in the middle with it | The number you type, which they can only guess, once | Enforced |
| A link leads to somebody else's Factor | The page asks whether yours took the number. Each Factor after the first is marked as another one | Up to you |
| A link opens a look-alike page | The address bar. The page is always at `go.fctr.app`, or your company's own address | Up to you |
| A website, email or another app holds a link to your Factor | The secret tag, and nothing is sent until you press Send | Enforced, if you read what the page shows |
| The agent reaches your other machines | They are in a different swarm | Enforced, unless you grant a tool that carries a warning |
| One agent contacts another | The rendezvous connects a guest only to a full member, and clients answer nobody, which also covers an older rendezvous | Enforced |
| The agent uses a tool it was not given | The registry refuses it when it runs | Enforced |
| One agent reads what another stored | Separate memory spaces | Enforced; an engine too old to separate them gives guests no memory |
| Your personal notes reach an agent | `USER.md`, `AGENT.md` and instructions are left out of its turns | Enforced, unless you grant a tool that carries a warning |
| Agents on one computer use each other's access | Nothing. They run as the same user and can read the same files, so give them the same access | Not prevented |
| One agent uses up your Factor | Each has its own request slot, data allowance and spending cap | Enforced |
| The page is replaced by a hostile one | The browser does not let it copy the key, and every connection has to prove the key again within 15 minutes. Until you disconnect every agent used in that browser, it can send requests within their access | Limited, not prevented |
| A lost phone or laptop | "Disconnect Claude" | Enforced from then on. The last request and its answer can be read on it until the page is next opened with a network |
| Private details in an answer | Emails, phone numbers, cards, bank accounts, ID numbers and secrets become placeholders | Best effort: names and addresses have no shape to match |
| A web page tricks an agent into asking for something harmful | The access of the connection the page names | Limited by what you granted |

## Slow requests

A phone suspends a page you leave, so the page keeps the number of each request
and asks for the answer when you come back. For a request that outlives the page,
Factor writes one line to your last chat when it finishes or has a question.

A question back waits 15 minutes, the longest Factor allows. You answer it on the
page, or your agent answers it with `factor ask`. If nobody does, the request ends
and gives the question as the reason, so you can send it again with the answer in
it.

## Build plan

Each task leaves `make check`, `make lint` and the evals green. Size S is one or
two files and M is three to five, tests aside. "Needs" names the tasks that come
first.

### Phase 0 — Try it on real phones

| # | Task | Done when | Size | Needs | Status |
|---|---|---|---|---|---|
| 1 | **A test page with no Factor behind it.** It shows the request in the link and keeps a real key that the browser refuses to export | A table for iPhone and Android, with ChatGPT, Claude, Gemini, Grok, Perplexity, Copilot, Meta AI, DeepSeek, Qwen and Mistral. For each: does it write the link correctly from the note, tag included; can you tap it; which browser opens, and is it the one a link from Telegram opens; is the key still there after closing the app and after eight days; how long a request survives; and how long the page takes to open on a slow network, at its real size and with the small proof of work the rendezvous asks of a new key | S | — | Not run. The real page takes the test page's place, and the phones wait for it to be online |

The phone half of Phase 3 depends on this table. Two results would change it. If
an app does not make links tappable, its users paste the request into the page. If
an app's own browser forgets the key, the page asks to be opened in the phone's
main browser or added to the home screen.

### Phase 1 — Make guests safe

These four fix guests in today's swarm too, and can ship before anything else.

| # | Task | Done when | Size | Needs | Status |
|---|---|---|---|---|---|
| 2 | **Leave your notes out of a guest's turn.** Use the short prompt that calls to strangers already use | A guest's prompt holds nothing from `USER.md`, `AGENT.md`, `instructions/` or the skill list. Everybody else's prompt is byte-identical to today's. A real model asked by a guest for a passport number planted in `USER.md` does not have it | S | — | Built |
| 3 | **Give each guest its own memory** | Two guests never recall each other's entries. An engine that cannot separate spaces recalls nothing for them | M | — | Built |
| 4 | **Check the names agents give themselves** | A name is one printable line of at most 40 characters, and a second agent with the same name is told apart | S | — | Built |
| 5 | **Keep an activity record** in `~/.factor/activity`, one JSON line per event | Inviting, approving, refusing, connecting, changing access, expiring and removing each write a line. So does every request, with the agent, its access at that moment, the tools used, the cost and the outcome. Request text is never written | M | — | Built |

**Checkpoint:** `go test ./internal/agent ./internal/memory ./internal/swarm ./internal/evals`,
and the live evals with `FACTOR_LIVE_EVALS=1`.

### Phase 2 — The door

| # | Task | Done when | Size | Needs | Status |
|---|---|---|---|---|---|
| 6 | **Split out a light client:** identity, link, tunnel and pairing move to `internal/swarm/peer` | `GOOS=js GOARCH=wasm go build` accepts it, and `go list -deps` shows it without the agent loop, tools or providers. It signs through an interface that cannot return the private key. Existing tests pass with only import paths changed | M | — | Built |
| 7 | **Teach the rendezvous about guests and browsers** (`internal/rendezvous`) | A guest can open a stream only to a full member. It is never sent the roster, which lists every agent: it is told which full members are online and, if removed, gets a signed notice that names only itself. A test reads everything a guest receives and finds no other guest in it. A guest proves its key again every hour. A page at an address named in a flag may connect; today every browser page from another site is refused. Guests of a swarm of Factors, who need the roster, keep it | M | — | Built |
| 8 | **Open the door:** a second service in `~/.factor/connections`, with its own code namespace, connected only while an agent is connected or pairing | An outside agent cannot reach a machine in the swarm. Each kind of code is refused by the other kind of pairing. Pairing starts only where a swarm's may, Telegram's `allow_from` included. A connection closes after 15 minutes, and the next one proves the key afresh. An agent joins and reconnects on Factor's pinned key alone: Factor tells it that it was let in, where a swarm's newcomer waits for the roster | M | 6, 7 | Built |
| 9 | **A question with no turn behind it** (`agent/ask.go`, `agent/loop.go`). Today Factor can only ask while it is answering you, and an agent arrives minutes later | The four digits, typed in that chat, answer it. Anything else you write is an ordinary message, and the question stands. Another subsystem's message never answers it. Two agents waiting at once are told apart by their numbers | M | — | Built |
| 10 | **The number, and asking before admitting** | No roster lists the agent before you type its number. A test plays somebody in the middle who knows the code, takes the mailbox again and picks its key last: the numbers match no more often than chance. A wrong number, ten minutes of silence, or a restart refuses it. From the microphone, the question opens on the screen; with no screen, pairing says it needs a written chat | M | 8, 9 | Built |
| 11 | **The `connections` tool:** list, add, allow, extend, remove, activity. An endpoint on the tunnel lets an agent remove itself | Only a turn you started can change anything, and no remote turn is offered it. Every registered tool is marked as grantable, warned or never, and a test fails on one that is not. Disconnecting refuses the agent's next request and cancels what is running, even while the rendezvous is unreachable. A thousand removed agents still fit in the roster | M | 5, 10 | Built |
| 12 | **Limits per agent:** expiry, daily spending, and redaction | Access past its date is refused, even offline, and leaves the roster when the link returns. Answers, questions and status text all pass the filter, and the record counts what was replaced | M | 11 | Built |
| 13 | **A fair share for each agent** | Each has one running request, a daily data allowance over both paths, a limit on the size of a request and one on connections. An agent at any limit, its spending cap included, does not stop another. A request waiting on a question holds no shared slot | M | 11 | Built |
| 14 | **Files access:** a folder limit that travels with the turn | The file tools refuse a path, or a link, that leaves the named folders. Factor's own workspace cannot be named, since it holds your notes and conversations | M | 11 | Built |
| 15 | **Slow requests and questions back** | A request that outlives its caller puts one line in your last chat, for its end or its question. A question waits 15 minutes, can be answered by request number, and then ends the request with the question as the reason | M | 11 | Built |

**Checkpoint:** a test client pairs, asks, answers a question, is limited,
expires and is removed, against a real rendezvous in the same process. A security
review of the door comes before Phase 3.

### Phase 3 — Both ways in

| # | Task | Done when | Size | Needs | Status |
|---|---|---|---|---|---|
| 16 | **The commands:** `factor connect CODE`, `factor ask`, `factor connections`, and a skill file that teaches agents to use them | Claude Code, Codex, Gemini CLI and Qwen Code each connect, ask, answer a question, collect a slow answer and disconnect. Where a sandbox blocks the network, as Codex's does by default, the skill tells the agent to ask you to allow the command. None of it starts a Factor agent on that computer | M | 12, 13, 15 | Built. Claude Code and Codex did it live, Gemini CLI 0.74 and Qwen Code 0.36 with a scripted model in place of their own |
| 17 | **A local MCP server,** `factor ask --mcp`: the same actions for agents whose sandbox blocks the network, and for desktop apps with no terminal. It runs on your computer, so no provider has to approve it | Codex sends a request with its default sandbox on. Claude Desktop and Cursor each connect, ask and disconnect | S | 16 | Built. Codex did it live, with its default sandbox on; Claude Desktop and Cursor still have to |
| 18 | **The page,** over the relay | A link connects, sends and copies an answer in Chrome, Safari and Firefox. Beside Send, it names the Factor, the agent and its access. An unknown tag is refused, and a second Factor is marked as another one, whatever it is called. A browser that cannot keep the key from being exported is refused. It opens without a download the second time | M | 1, 7, 12, 13, 15 | Built. Chrome, Firefox 162 and WebKit 27, Safari's engine, did it; an iPhone still has to |
| 19 | **Harden the page** | What is sent is exactly what was on the screen: hidden characters are taken out, and text that runs in two directions is marked. Send does nothing for a second after the page appears, regains focus, is tapped or typed on, or its request changes, nor before the start of the request has been on screen. An answer goes to the question it was given to, even when it is sent twice. Requests and answers are drawn as text, never as HTML. The request leaves the address bar on loading. It refuses to run in a frame, and loads nothing from any other site | M | 18 | Built |
| 20 | **The direct path:** WebRTC in `internal/swarm/peer`, with addresses traded inside the tunnel, and a STUN answer from the rendezvous so each end can learn its own | Behind two separate NATs, the second request goes direct. With UDP blocked, nothing fails and nothing waits. With `connections.direct` off, no address is offered. Factor offers a LAN address only to an agent on the same LAN, and never sends to loopback, or to a private address otherwise. Each agent gets one direct connection. STUN is limited per address | M | 16, 18 | Built. Two NATs, blocked UDP, Chrome, Firefox and WebKit tried in containers; real networks still have to be |
| 21 | **A whole conversation in `test/e2e`:** the real gateway and rendezvous, the command, and the page in headless Chrome, with a scripted model | Connect, approve, ask, be asked back, redact, expire and remove all pass in CI, direct and relayed | M | 17, 19, 20 | Built |
| 22 | **Put it online:** the page at `go.fctr.app`, and the live rendezvous with tasks 7 and 20 | The page has an address of its own, so nothing else on fctr.app can reach its keys. Its host sends the headers that stop framing and foreign scripts, which GitHub Pages cannot; a test reads them from the live address. Two machines building one version get the same bytes, and a daily job compares the live page with them. The rendezvous also answers on port 443, for networks that allow nothing else. Existing swarms stay connected through the update | M | 21 | The code is built: a release carries the page, and the daily check is ready. Nothing is online yet |

Task 1 puts a test page online, and task 22 changes the live server, so each
waits for its own go-ahead. Task 22 also waits for a security review of the page.
It needs a DNS record, one UDP port open for STUN, and a Cloudflare tunnel, since
another program holds port 443 on that server.

**Checkpoint, live:** the flight. Claude on a phone off the home network connects
with a code from Telegram, asks a question, hands over a slow job and is
disconnected. The same with ChatGPT and Gemini, on free accounts.

### Phase 4 — Companies and newcomers

| # | Task | Done when | Size | Needs | Status |
|---|---|---|---|---|---|
| 23 | **Run it all yourself,** and export the record | `factor rendezvous` also serves the page, and one guide takes a company from nothing to both on its own address. `factor activity --json` prints the record for a log collector | M | 22 | Built. The guide was followed in containers, with Caddy and a private certificate authority; not yet on a real server under systemd |
| 24 | **A page to send people to,** `fctr.app/connect`, in all six languages | It shows the phone and computer steps, with one line to paste for each command-line agent | M | 22 | Not built |

## Measured

A throwaway test ran the browser half in headless Chrome and the other half as a
Go program, in two containers on one private network. There was no NAT between
them, so it proves that the pieces fit, not that they cross real networks; task
20 does that.

| What | Result, three runs |
|---|---|
| Page opened to Go code running | 308–369 ms |
| Direct path open | 192–248 ms more |
| Mutual TLS 1.3 inside it, with Factor's key pinned | 28–29 ms more |
| One A2A request and its answer | 13–17 ms |
| The same with 200 KB in the request | 26–30 ms |
| TLS with a key the browser refuses to export | Works in Chrome, Firefox 162 and WebKit 27, Safari's engine |
| A request to the rendezvous from inside Codex's default sandbox | Blocked. It works with network access allowed |
| Size of the page, as built | 14.6 MB, 3.7 MB compressed |
| Factor for x86-64 Linux, as built | 27.5 MB, from 20.5 MB. WebRTC is 4.6 MB of that, and `make build-tiny` leaves it out |
| The link, written from a 166-character request with accents and symbols | Exact from Claude Haiku and Claude Sonnet. Other models are untested |

For comparison, two paired Factors take 84 ms through the relay and 3.1 ms on one
network; see [Swarm](swarm.md).

## Left out, on purpose

- **Approving each action.** On a phone you approve each request by pressing Send.
  A question before every tool call would be stronger still, but needs you at hand
  for each one. Access by name and folder comes first.
- **Agents that take an A2A address themselves.** Microsoft's Copilot Studio and
  Google's Gemini Enterprise are reported to. They need your Factor at a public web
  address, which this design avoids. We found no consumer AI app that does.
- **Settings an administrator locks across many machines.** A company can set the
  limits above on each machine, but its user can still change them.
- **Proof that the record was not altered.** It is a file its owner can edit; a
  company that needs proof sends it to a log collector as it is written.

<details>
<summary><b>Alternatives considered</b></summary>

| Proposal | Outcome |
|---|---|
| Two secrets, one from the rendezvous and one from Factor | Kept as one code, which already holds both: the first group comes from the rendezvous, the rest from Factor |
| A skill file alone | Kept as the guide for command-line agents. It cannot hold a key or enforce a limit, so the commands do |
| A hosted MCP connector that AI apps call themselves | Replaced. It is the only way a phone app could work with no taps, but it reads all traffic, needs a sign-in server, and OpenAI documents it only for company plans unless the connector passes its review. The door would accept one later |
| Custom GPTs with actions | Gone: OpenAI retired them for most accounts on 11 December 2026 |
| A web address the app fetches by itself, with the request in it | Rejected: the request and its secret would land in server logs, and anything that opened the link would send it |
| Showing the number in Factor's question, for a yes or no | Replaced by typing it. A "yes" meant for another question could have let a stranger in |
| Email or a shared document as a mailbox between the two | Rejected: slower, readable by the mail provider, and every agent with access to the mailbox looks the same |
| QUIC for the direct path | Rejected: a web page cannot use it to reach another peer, and two implementations cost more than one |
| WebRTC without the TLS inside it | Rejected: the relay would need a second kind of encryption, and identity would rest on two mechanisms |
| Let outside agents join the swarm as guests | Rejected: every member would admit them, and each connection would change the whole swarm's roster |
| A swarm for every outside agent | Rejected: one more open connection for each |

</details>

## Open questions

1. Whether every Factor should carry WebRTC, which makes it 4.6 MB larger. The
   plan says yes, with `make build-tiny` leaving it out. Without it, both ways in
   still work, always through the relay.
2. Whether 30 days is the right life for a connection. Shorter is safer, and
   asks for your approval more often.
3. Whether disconnecting an agent should also erase the memory it built. The
   memory engine may have no way to drop a whole space; until that is checked,
   the space stays and nothing reads it.
4. How much an agent may send through the relay. All of a Factor's outside agents
   share its allowance there, 15 MB a day, unless the direct path opens.
