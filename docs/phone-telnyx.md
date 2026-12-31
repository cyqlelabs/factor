# Phone setup — Telnyx

Everything it takes to make Factor answer a Telnyx number: what to create in the
portal, what `factor init` asks, and how to tell whether the line is really up.
[Twilio](phone-twilio.md) is the other carrier — a little less setup, a little
more per minute.

## What you need

| | Where | Skip it if |
|---|---|---|
| A number with Voice (and SMS, for texts) | [portal.telnyx.com](https://portal.telnyx.com) → Numbers | — |
| A Call Control Application, and its connection id | Voice → Programmable Voice, as a Voice API application | — |
| API key **and** public key | Auth → API Keys | — |
| Deepgram API key | [console.deepgram.com](https://console.deepgram.com) | you pick a local speech-to-text tier |
| ElevenLabs API key | [elevenlabs.io](https://elevenlabs.io) | you pick a local text-to-speech tier |

The gateway has to be running to pick up, so this wants a machine that stays on.

## At Telnyx

1. **Buy a number** with Voice enabled.
2. **Create a Call Control Application** under Voice → Programmable Voice, where
   the portal calls it a Voice API application. The form insists on a webhook
   URL: give it any `https://` address, since Factor replaces it on every start.
   Copy the application's id; that is the `connection_id`.
3. **Copy both keys** from Auth → API Keys: the V2 API key, and the public key
   on the same page.
4. **For calls Factor places:** under Voice → Outbound Voice, open a profile,
   add your country to its allowed destinations, and add the application to it.
   A new account's profile may allow only the US and Canada, and Telnyx opens
   some countries, Argentina among them, only to accounts at its **Verified**
   level. Account → Account Levels lists what yours still needs. Incoming calls
   need none of this.
5. **For SMS only:** assign the number to a messaging profile. Factor attaches
   the number to the Call Control Application itself, but it does not touch
   messaging.
6. **On a trial account:** verify your own phone under Numbers → Verified
   Numbers. Until you upgrade, Telnyx connects calls only to and from that one
   number, for at most 10 minutes each.

The public key is not optional. Telnyx signs its webhooks, the voice shell
refuses ones it cannot verify, and Factor's config validation rejects the
section outright rather than letting every call fail at the carrier.

## In Factor

```bash
factor init     # Channels step → "Set up phone calls and SMS?" → Telnyx
```

The wizard reads the Call Control Application back before accepting anything,
which proves both credentials at once: a bad key is rejected, and a connection
id belonging to some other account is not found. It prints the application name
on success and refuses an inactive one. Then it asks for the public key, the
number you bought, your own number, the public address, the language, the [speech
tier](../README.md#phone-calls-and-sms), the voice keys, and what Factor should
do when it needs you and you are not in a chat.

What lands in `~/.factor/config.json`:

```json
"channels": {
  "phone": {
    "carrier": "telnyx",
    "phone_number": "+15550002222",
    "user_number": "+15550001111",
    "telnyx_api_key": "KEY…",
    "telnyx_connection_id": "…",
    "telnyx_public_key": "…",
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
     Source: docs/assets/phone-telnyx.mmd — rebuild with: make diagrams -->

<p align="center">
  <img src="https://raw.githubusercontent.com/cyqlelabs/factor/main/docs/assets/phone-telnyx.png" width="412"
       alt="Your phone dials Telnyx, which posts a signed webhook to a public URL — a tunnel or reverse proxy — in front of the voice shell on port 8723. The shell sends the call's audio and the questions to the Factor agent loop over loopback, on 127.0.0.1:8724. Factor has the audio transcribed by Deepgram or a local speech server, which also renders a local voice; an ElevenLabs voice comes straight to the shell. Factor drives the shell through a control API on 127.0.0.1:8722. On every start the shell attaches the number and points its webhook at itself.">
</p>

Patter auto-configures Twilio and never Telnyx, so Factor does that part itself.
On every start, once the public hostname is known, it PATCHes the number's
`connection_id` to your application and sets the application's
`webhook_event_url` to wherever the shell is answering. A rotating tunnel keeps
working and there is nothing to click in the portal.

If the attach fails, the shell logs it and carries on, so a number you assigned
in the portal keeps working.

Beyond that, Patter terminates the media stream. Factor decides when you have
finished a sentence, stops talking when you interrupt, and answers with the same
memory, tools and sessions it has in every other channel. ElevenLabs renders linear PCM at 16 kHz for Telnyx, so nothing
transcodes on the way out.

## Beyond the first call

[What both carriers share](phone.md) has the rest:

- [a public URL that stays put](phone.md#make-the-public-url-stable), which daily
  use needs: the default tunnel changes its address;
- [who may call, and whom Factor may call](phone.md#the-rails): only you, until you
  add somebody;
- [how Factor knows who is calling](phone.md#who-is-calling) by their voice.

## Two machines, one number

Each start takes the number, so two machines with the same settings would keep
taking the line from each other. Let one of them answer, and set up the other to
place calls only:

1. In the Telnyx portal, create a second Voice API application. It is free, and
   it needs the same outbound voice profile as the first.
2. On the machine that only places calls, put that application's id in
   `telnyx_connection_id` and set `"answer_calls": false`.
3. Give that machine a public address of its own. Calls it places report back to
   it, so the two cannot share one.

Both show the same number to whoever they call.

## When it does not work

`~/.factor/logs/voiceshell.log` is the voice shell's own log, and the first
place to look. It says `telnyx webhook set` with the URL once the carrier has
been pointed at this process.

| Symptom | Usually | Fix |
|---|---|---|
| Startup refuses the section over `telnyx_public_key` | the key is missing | copy it from Auth → API Keys; without it the shell rejects every webhook |
| `factor status` says the voice shell is not answering | the gateway is not running, or Patter is still installing | start `factor gateway`, watch the log |
| The number rings but Factor never picks up | the webhook never got set — the log will say so | check the API key can write to the application, or set `webhook_url` by hand in the portal |
| The log says it could not attach the number | the number is not on this Telnyx account, or its order is still pending | check it is active under My Numbers |
| The log says `invalid or missing Ed25519 signature` | the public key belongs to another account, or is not the public key | copy it again from Auth → API Keys, exactly as shown |
| Your call is refused or hung up immediately | the caller is not on the allowlist | check `user_number` and `allow_from` |
| Your call never reaches the log | a trial account, and your phone is not verified | verify it under Numbers → Verified Numbers |
| Factor picks up but never speaks | no ElevenLabs key, or a local speech server that is not answering | `factor status` names the tier; the log says when it fell back to the cloud |
| Texts are rejected | the number has no messaging profile | assign one in the portal |
| Startup complains about `phone_number` or `user_number` | not E.164 | write them as `+15550001234` |
| `getpatter` will not install | Python older than 3.11, and no uv to fetch a newer one | install [uv](https://docs.astral.sh/uv/) or a newer Python (Windows finds it through the `py` launcher), or set `channels.phone.command` to one |
