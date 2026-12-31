# Phone — what both carriers share

A permanent address for the line, who may call and be called, and how Factor
knows a caller by voice. To set a number up, start with your carrier's page:
[Twilio](phone-twilio.md) or [Telnyx](phone-telnyx.md).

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
`/webhooks/` takes the carrier's requests (Telnyx calls `/webhooks/telnyx/voice`)
and `/ws/` the call's audio.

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
with the transcript, into whichever conversation asked for the call. Both refuse to
run without being told whose phone to reach. Asked on a call to call back, Factor
waits until you have hung up.

The report says so when the phone it rang was yours, and names any other call whose
report is still to come. Factor keeps it in memory word for word. Its own conclusions
from it stay out until you reply, so if a call was meant to find something out that
should be remembered, confirm it in the chat.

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
