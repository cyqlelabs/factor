# Phone setup — Twilio

Everything it takes to make Factor answer a Twilio number: what to click in the
portal, what `factor init` asks, and how to tell whether the line is really up.
[Telnyx](phone-telnyx.md) is the other carrier — cheaper per minute, a little
more setup.

## What you need

| | Where | Skip it if |
|---|---|---|
| A number with Voice (and SMS, for texts) | [console.twilio.com](https://console.twilio.com) → Phone Numbers | — |
| Account SID and auth token | the console home page | — |
| Deepgram API key | [console.deepgram.com](https://console.deepgram.com) | you pick a local speech-to-text tier |
| ElevenLabs API key | [elevenlabs.io](https://elevenlabs.io) | you pick a local text-to-speech tier |

The gateway has to be running to pick up, so this wants a machine that stays on.

## At Twilio

Buy the number, copy the account SID and auth token. That is the whole portal
side.

Leave the number's voice webhook alone: Patter rewrites it every time the voice
shell starts, which is what lets the public URL move between restarts.

**On a trial account** Twilio only connects to numbers you have verified. Add
your own under Verified Caller IDs first, or every test call and text is
rejected before Factor ever sees it.

## In Factor

```bash
factor init     # Channels step → "Set up phone calls and SMS?" → Twilio
```

The wizard asks for the SID and token and reads the account back from Twilio
before accepting them — it prints the account name on success and refuses a
suspended account. Then it asks for the number you bought, your own number, a
public address if you have one, the language, the [speech
tier](../README.md#phone-calls-and-sms), the voice keys, and what Factor should
do when it needs you and you are not in a chat. Nothing is written until it all
verifies.

What lands in `~/.factor/config.json`:

```json
"channels": {
  "phone": {
    "carrier": "twilio",
    "phone_number": "+15550002222",
    "user_number": "+15550001111",
    "twilio_account_sid": "AC…",
    "twilio_auth_token": "…",
    "stt_api_key": "<deepgram>",
    "elevenlabs_api_key": "…",
    "language": "en"
  }
}
```

The rest defaults: `stt.provider` deepgram, `tts.provider` elevenlabs,
`proactive` sms, `max_call_minutes` 15, `tunnel` quick, control port 8722,
bridge port 8724. Both numbers must be E.164 (`+15550001234`) or the channel
refuses to start.

## Bring the line up

```bash
factor gateway     # first start builds ~/.factor/voice-venv and installs Patter
factor status      # number, speech tier, voice-shell health
```

Patter needs Python 3.11 or newer. Factor installs it, with the voice detector
that tells where your sentences end, into a virtualenv of its own, so the first
start takes a minute or two. The `phone:` line of `factor status`
should then say `voice shell healthy`. Call the number from `user_number` — Factor greets you as
soon as it picks up, because silence on answer reads as a dropped call.

## How a call gets to the agent

<!-- A PNG, not a mermaid fence: the GitHub mobile app shows mermaid as raw code.
     Source: docs/assets/phone-twilio.mmd — rebuild with: make diagrams -->

<p align="center">
  <img src="https://raw.githubusercontent.com/cyqlelabs/factor/main/docs/assets/phone-twilio.png" width="412"
       alt="Your phone dials Twilio, whose voice webhook — re-pointed on every start — reaches a public URL, a tunnel or reverse proxy, in front of the voice shell on port 8723. The shell sends the call's audio and the questions to the Factor agent loop over loopback, on 127.0.0.1:8724. Factor has the audio transcribed by Deepgram or a local speech server, which also renders a local voice; an ElevenLabs voice comes straight to the shell. Factor drives the shell through a control API on 127.0.0.1:8722.">
</p>

Patter terminates the media stream. Factor decides when you have finished a
sentence, stops talking when you interrupt, and answers with the same memory,
tools and sessions it has in every other channel. ElevenLabs
renders µ-law at 8 kHz for Twilio, so nothing transcodes on the way out.

## Make the public URL stable

`tunnel: "quick"` — the default — uses Patter's built-in Cloudflare quick
tunnel, through a `cloudflared` Factor installs itself. It is fine for a first
call and **not** fine for daily use: the hostname rotates and first legs
occasionally drop.

For real use, give the shell a permanent address and point Factor at it.
`factor init` asks for that address; in `~/.factor/config.json` it is:

```json
"tunnel": "none",
"webhook_url": "phone.example.com"
```

Any HTTPS reverse proxy that passes WebSockets will do. Send it to the webhook
port, `sidecar_port + 1` (8723 by default), and forward only two prefixes:
`/webhooks/` takes the carrier's requests and `/ws/` the call's audio.

Factor's own endpoints, the brain bridge and the shell's control API, always
bind `127.0.0.1` and share a bearer secret regenerated every boot.

<details>
<summary>With a free Cloudflare tunnel and a domain on Cloudflare</summary>

1. Install
   [cloudflared](https://developers.cloudflare.com/cloudflare-one/networks/connectors/cloudflare-tunnel/downloads/),
   sign in, and create the tunnel and its DNS name:

   ```bash
   cloudflared tunnel login
   cloudflared tunnel create factor-phone      # prints the tunnel id
   cloudflared tunnel route dns factor-phone phone.example.com
   ```

2. Write `~/.cloudflared/config.yml`:

   ```yaml
   tunnel: <tunnel id>
   credentials-file: /home/you/.cloudflared/<tunnel id>.json
   ingress:
     - hostname: phone.example.com
       path: ^/(webhooks|ws)/
       service: http://127.0.0.1:8723
     - service: http_status:404
   ```

3. Run it with `cloudflared tunnel run`. To start it at boot on Linux:

   ```bash
   sudo cloudflared --config /home/you/.cloudflared/config.yml service install
   ```

</details>

## Two machines, one number

Each start takes the number, so two machines with the same settings would keep
taking the line from each other. Set `"answer_calls": false` on the one that only
places calls, and give it a public address of its own: calls it places report back
to it.

## The rails

A phone number is dialable by anyone and a call costs money, so everything is
closed until you open it: only `user_number` can call in (`allow_from` adds
more, `"*"` opens the line to everyone and logs a security warning), only
`user_number` can be dialed (`allow_call_to` adds more; there is deliberately no
wildcard), and calls are cut off at `max_call_minutes`. A caller who is not
allowed is hung up at the carrier *and* refused by the bridge. The audio socket is
as public as the webhook, so the shell takes a stream only for a call the carrier
announced in a signed webhook, or one Factor placed.

Everybody in `allow_from` talks to Factor as you do, your tools and memory included.
Somebody who is only in `allow_call_to` gets a conversation when Factor calls them:
they can hear what it called about, leave you a message and save their voice, and
Factor has no other tool, none of its memory and none of what you wrote in `USER.md`
while they are on the line. Every call to them starts over, with nothing of what was
said on the last one.

Two tools appear once the channel is configured: `phone_sms` sends a text, and
`phone_call` dials and reports back — answered, no answer, busy or voicemail —
with the transcript, into whichever conversation asked for the call.
Asked on a call to call back, Factor waits until you have hung up.

Factor ends a call itself. Say goodbye, or that you need nothing more, and it says
goodbye and hangs up; you have a second and a half after its last word to add
something and keep the line. It also hangs up after a minute in which neither of
you says a word.

## Who is calling

With a local speech tier Factor recognizes callers by voice; `speaker_id: false`
turns it off. Anyone it already knows at the PC's microphone is known here too.
For anyone else:

1. They say their name on a call: "Hi, I'm Lucía."
2. Factor asks them to go somewhere quiet and tell it something in two or three
   sentences. Three seconds of talk save the voice, in one go or in pieces and
   even if they hang up; the next seven make it surer.
3. From then on Factor knows them, on any phone and at the microphone.

A voice it cannot place with confidence stays unnamed, and it asks rather than
guesses. Short answers and noisy lines are the usual reason. Recognizing somebody
opens nothing: who may call is still decided by number, and every caller on the
same number shares one conversation. "Forget Lucía's voice" deletes it. The
voices are kept on this machine, in `~/.factor/voice-speakers.json`.

A voice belongs to the model that heard it. When a new version of Factor, or
`speech_server.speaker_model`, changes the model, everybody says their name once
more.

## When it does not work

`~/.factor/logs/voiceshell.log` is the voice shell's own log, and the first
place to look.

| Symptom | Usually | Fix |
|---|---|---|
| `factor status` says the voice shell is not answering | the gateway is not running, or Patter is still installing | start `factor gateway`, watch the log |
| The number rings, then Twilio plays an error | the webhook points at a tunnel hostname that has since rotated | restart the gateway, or move to `tunnel: "none"` with a stable `webhook_url` |
| Your call is refused or hung up immediately | the caller is not on the allowlist, or a trial account with an unverified caller id | check `user_number` / `allow_from`, and Verified Caller IDs at Twilio |
| Factor picks up but never speaks | no ElevenLabs key, or a local speech server that is not answering | `factor status` names the tier; the log says when it fell back to the cloud |
| Texts never arrive | the number has no SMS capability, or trial restrictions | check the number's capabilities in the console |
| Startup complains about `phone_number` or `user_number` | not E.164 | write them as `+15550001234` |
| `getpatter` will not install | Python older than 3.11, and no uv to fetch a newer one | install [uv](https://docs.astral.sh/uv/) or a newer Python (Windows finds it through the `py` launcher), or set `channels.phone.command` to one |
