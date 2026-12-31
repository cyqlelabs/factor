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

## Beyond the first call

[What both carriers share](phone.md) has the rest:

- [a public URL that stays put](phone.md#make-the-public-url-stable), which daily
  use needs: the default tunnel changes its address;
- [who may call, and whom Factor may call](phone.md#the-rails): only you, until you
  add somebody;
- [how Factor knows who is calling](phone.md#who-is-calling) by their voice.

## Two machines, one number

Each start takes the number, so two machines with the same settings would keep
taking the line from each other. Set `"answer_calls": false` on the one that only
places calls, and give it a public address of its own: calls it places report back
to it.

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
