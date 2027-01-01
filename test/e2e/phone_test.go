//go:build e2e && linux

package e2e

import (
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	greeting  = "soy tu asistente" // to whoever calls in
	opening   = "Hola, te llamo de parte de Ana por la cena de mañana a la noche."
	voicemail = "Te vuelvo a llamar más tarde"
)

// theApology is what a caller hears when something fails, as it is spoken.
var theApology = []string{"algo falló de mi lado", "¿Me lo repetís?"}

// askedToCall is a model that calls Marta when told to, says how the call
// went, and otherwise thinks what the test says.
func askedToCall(think func(asked) answer) func(asked) answer {
	return func(a asked) answer {
		switch {
		case a.says("Outbound call to"):
			return say("Hablé con Marta.")
		case a.says("llamá a Marta"):
			return use("phone_call", map[string]any{"to": martaNumber,
				"goal": "avisarle que la cena es a las nueve", "first_message": opening})
		case a.result && strings.HasPrefix(a.told, "Dialling"):
			return say("La estoy llamando.")
		}
		return think(a)
	}
}

// The user has Factor call somebody who is on the list of people it may call
// and not on the list of people who may call it. Every sentence of hers was
// refused as an unknown caller's, and answered with the same apology.
func TestSomebodyFactorCallsIsAnswered(t *testing.T) {
	w := start(t, setting{noVoice: true}, askedToCall(func(a asked) answer {
		switch {
		case a.says("quién habla"):
			return say("Soy el asistente de Ana, te llamo por la cena.")
		case a.says("a qué hora"):
			return say("La cena es a las nueve.")
		case a.says("llego a las diez"):
			return say("Se lo digo. ¿Algo más?")
		case a.says("nada más, chau"):
			return use("phone_hang_up", map[string]any{"goodbye": "Gracias, hasta luego."})
		}
		return say("No sé de qué me hablan.")
	}))
	w.telegram.write("llamá a Marta y decile que la cena es a las nueve")
	w.telegram.next(t, "Ana", "La estoy llamando")

	marta := w.phones.rings(martaNumber)
	marta.hears(opening)
	for _, turn := range [][2]string{
		{"¿Quién habla?, ¿quién habla?", "Soy el asistente de Ana"},
		{"¿Y a qué hora es?", "La cena es a las nueve"},
		{"Decile que llego a las diez", "Se lo digo"},
	} {
		marta.isQuiet()
		marta.says(turn[0])
		marta.hears(turn[1])
	}
	heard := w.model.once(t, "a qué hora")
	marta.isQuiet()
	marta.says("No, nada más, chau")
	marta.hears("hasta luego")
	marta.isHungUp()
	marta.speech.nothingMore(t, "Marta")

	// She is not the user: none of the user's things, nor what works them.
	if strings.Contains(heard.context+heard.told, aboutTheUser) {
		t.Error("the model was told about the user while talking to somebody else")
	}
	if !strings.Contains(heard.context, `"es"`) {
		t.Error("the model was not told which language the call's voice speaks")
	}
	if !slices.Equal(heard.tools, []string{"phone_hang_up"}) {
		t.Errorf("somebody Factor called could have it use %q", heard.tools)
	}

	w.telegram.next(t, "Ana", "Hablé con Marta")
	if outcome := w.model.once(t, "Outbound call to"); !strings.Contains(outcome.told, "llego a las diez") {
		t.Errorf("what Marta said never reached Ana: %q", outcome.told)
	} else if !strings.Contains(outcome.told, "you said goodbye and ended it") {
		t.Errorf("Ana was not told who ended the call: %q", outcome.told)
	}
}

// Whoever picks up says hello before anything else. It cost them the opening
// line, and five seconds until the model had written another.
func TestAHelloDoesNotCostTheOpening(t *testing.T) {
	w := start(t, setting{noVoice: true}, askedToCall(func(a asked) answer {
		if a.says("a qué hora") {
			return say("La cena es a las nueve.")
		}
		return say("Hola, ¿quién habla?")
	}))
	w.telegram.write("llamá a Marta y avisale de la cena")
	w.telegram.next(t, "Ana", "La estoy llamando")
	marta := w.phones.rings(martaNumber)
	marta.speech.hear("¿Hola?")
	marta.said <- speechClip[:len(speechClip)/2]
	marta.hears(opening)
	eventually(t, "Factor going quiet for the hello", func() bool { return marta.cleared.Load() > 0 })
	before := marta.sounds.Load()
	eventually(t, "the opening going on", func() bool { return marta.sounds.Load() > before })
	marta.isQuiet()
	marta.speech.nothingMore(t, "Marta")

	marta.says("¿Y a qué hora es?")
	marta.hears("La cena es a las nueve")
	if asked := w.model.once(t, "a qué hora"); !strings.Contains(asked.told, "¿Hola?") {
		t.Errorf("the model was not told of the hello: %q", asked.told)
	}
}

// Calling the same person again is a new call. Factor answered the hello of the
// second with a goodbye, because the last thing it had in front of it was the "I
// have to go" they had hung up on the first with.
func TestASecondCallStartsAnew(t *testing.T) {
	leaving := make(chan struct{})
	w := start(t, setting{noVoice: true}, askedToCall(func(a asked) answer {
		switch {
		case a.says("me tengo que ir"):
			close(leaving)
			time.Sleep(time.Second) // they are gone before this is answered
			return say("Hasta luego.")
		case strings.Contains(a.context, "me tengo que ir"):
			return use("phone_hang_up", map[string]any{"goodbye": "Dale, no te demoro más."})
		}
		return say("La cena es a las nueve.")
	}))
	w.telegram.write("llamá a Marta y avisale de la cena")
	w.telegram.next(t, "Ana", "La estoy llamando")
	marta := w.phones.rings(martaNumber)
	marta.hears(opening)
	marta.isQuiet()
	marta.says("Perdón, ahora me tengo que ir")
	<-leaving
	marta.end()
	w.telegram.next(t, "Ana", "Hablé con Marta")

	w.telegram.write("llamá a Marta de nuevo")
	w.telegram.next(t, "Ana", "La estoy llamando")
	marta = w.phones.rings(martaNumber)
	// The same words, which are not rendered a second time.
	eventually(t, "the opening of the second call", func() bool { return marta.sounds.Load() > 0 })
	marta.isQuiet()
	marta.says("Hola, ¿quién es?")
	marta.hears("La cena es a las nueve")
	marta.isQuiet()
	marta.isStillUp()
}

// One thing going wrong costs one apology, and the call goes on.
func TestACallOutlivesAFailure(t *testing.T) {
	failed := false
	w := start(t, setting{noVoice: true}, func(a asked) answer {
		if a.says("primera") && !failed {
			failed = true
			return broken
		}
		return say("Ahora sí te escucho bien.")
	})
	owner := w.phones.call(ownerNumber)
	owner.hears(greeting)

	owner.isQuiet()
	owner.says("Esta es la primera pregunta")
	owner.hears(theApology...)
	owner.isQuiet()
	owner.says("Esta es la segunda")
	owner.hears("Ahora sí")

	owner.isQuiet()
	owner.speech.deaf.Store(2) // the early read and the one after it
	owner.says("Esta no se transcribe")
	owner.hears(strings.Join(theApology, ". ")) // no turn to stream it: one piece
	owner.isQuiet()
	owner.says("Esta es la cuarta")
	owner.hears("Ahora sí")
	owner.isQuiet()
	owner.speech.nothingMore(t, "the caller")
	owner.isStillUp()
}

// Being somebody Factor may call is not being somebody who may call it.
func TestWhoMayNotCallIsHungUpOn(t *testing.T) {
	w := start(t, setting{noVoice: true}, func(asked) answer { return say("Hola.") })
	marta := w.phones.call(martaNumber)
	marta.isHungUp()
	if spoken := marta.speech.all(); len(spoken) != 0 {
		t.Errorf("a caller who may not call was told %q", spoken)
	}
	if len(w.model.when("")) != 0 {
		t.Error("the model was asked about a caller who may not call")
	}
}

// The user calling is the user: their Factor knows them and can do things.
func TestTheOwnerCallsIn(t *testing.T) {
	w := start(t, setting{noVoice: true}, func(a asked) answer {
		if a.says("qué hora") {
			return say("Son las tres.")
		}
		return use("phone_hang_up", map[string]any{"goodbye": "Hasta mañana."})
	})
	owner := w.phones.call(ownerNumber)
	owner.hears(greeting)
	owner.isQuiet()
	owner.says("¿Me decís qué hora es?")
	owner.hears("Son las tres")
	owner.isQuiet()
	owner.says("Bueno, chau")
	owner.hears("Hasta mañana")
	owner.isHungUp()

	heard := w.model.once(t, "qué hora")
	if !strings.Contains(heard.context, aboutTheUser) {
		t.Error("the model was not told whose call it was on")
	}
	if !heard.mayUse("exec") || !heard.mayUse("phone_call") {
		t.Errorf("the owner's call could use only %q", heard.tools)
	}
}

// This machine's clock is a little behind the carrier's, which happens to a box
// that sets its own. Its calls were announced from the future, and turned away.
func TestAClockBehindTheCarriers(t *testing.T) {
	w := start(t, setting{noVoice: true}, func(asked) answer { return say("Son las tres.") })
	w.phones.ahead = 3 * time.Second
	owner := w.phones.call(ownerNumber)
	owner.hears(greeting)
	owner.isQuiet()
	owner.says("¿Me decís qué hora es?")
	owner.hears("Son las tres")
	owner.end()
}

// Asked on a call to hang up and call somebody else, Factor calls them. The
// model left their number out, and the user's own phone rang again, with the
// message meant for the other person and an apology for a wrong number.
func TestSomebodyElseIsCalledAfterTheUser(t *testing.T) {
	const goal, toAna = "avisarle que la cena es a las nueve", "Hola Ana, la cena es a las nueve."
	callMarta := askedToCall(func(asked) answer { return say("Se lo digo.") })
	w := start(t, setting{noVoice: true}, func(a asked) answer {
		switch {
		case a.says("Outbound call to " + ownerNumber):
			return use("phone_call", map[string]any{"goal": goal, "first_message": opening})
		case a.result && strings.Contains(a.told, `missing required argument "to"`):
			return use("phone_call", map[string]any{"goal": goal, "first_message": opening, "to": martaNumber})
		case a.says("llamame"):
			return use("phone_call", map[string]any{"goal": goal, "first_message": toAna, "to": "owner"})
		case a.says("Cortá"):
			return use("phone_hang_up", map[string]any{"goodbye": "Dale, ahora la llamo."})
		}
		return callMarta(a)
	})
	w.telegram.write("llamame y contame de la cena")
	w.telegram.next(t, "Ana", "La estoy llamando")
	owner := w.phones.rings(ownerNumber)
	owner.hears(toAna)
	owner.isQuiet()
	owner.says("Cortá y llamá a Marta, y decile lo mismo")
	owner.hears("ahora la llamo")
	owner.isHungUp()

	marta := w.phones.rings(martaNumber)
	w.telegram.next(t, "Ana", "La estoy llamando")
	marta.hears(opening)
	marta.isQuiet()
	marta.says("Decile que llego a las diez")
	marta.hears("Se lo digo")
	marta.isQuiet()
	marta.end()
	w.telegram.next(t, "Ana", "Hablé con Marta")
	w.telegram.nothingMore(t, "Ana")
	w.phones.ringsNobodyElse()
}

// The user's own phone is rung by mistake and Marta's right after it, so the
// first call is reported while the second is up. The model took "I'm not Marta"
// for what was said on Marta's number, and told the user that it was wrong.
func TestAReportIsNotTakenForTheOtherCall(t *testing.T) {
	const goal = "avisarle que la cena es a las nueve"
	call := func(to string) answer {
		return use("phone_call", map[string]any{"goal": goal, "first_message": opening, "to": to})
	}
	w := start(t, setting{noVoice: true}, func(a asked) answer {
		switch {
		case a.says("Outbound call to " + ownerNumber):
			return say("Llamé a tu teléfono por error.")
		case a.says("Outbound call to " + martaNumber):
			return say("Hablé con Marta.")
		case a.says("llamá a Marta"):
			return call("owner")
		case a.result && strings.HasPrefix(a.told, "Dialling "+ownerNumber):
			return call(martaNumber)
		case a.result && strings.HasPrefix(a.told, "Dialling "+martaNumber):
			return say("La estoy llamando.")
		case a.says("No soy Marta"):
			return use("phone_hang_up", map[string]any{"goodbye": "Perdón, me equivoqué de número."})
		case a.says("llego a las diez"):
			return say("Se lo digo.")
		}
		return say("?")
	})
	w.telegram.write("llamá a Marta y avisale de la cena")
	owner := w.phones.rings(ownerNumber)
	marta := w.phones.rings(martaNumber)
	w.telegram.next(t, "Ana", "La estoy llamando")
	owner.hears(opening)
	// The same words, so they were rendered once for both.
	eventually(t, "the opening on Marta's phone", func() bool { return marta.sounds.Load() > 0 })
	owner.isQuiet()
	marta.isQuiet()

	owner.says("No soy Marta, este es mi número")
	owner.hears("me equivoqué de número")
	owner.isHungUp()
	w.telegram.next(t, "Ana", "Llamé a tu teléfono por error")
	first := w.model.once(t, "Outbound call to "+ownerNumber).told
	for _, want := range []string{"the user's own phone", "No soy Marta", martaNumber, "has not been reported yet"} {
		if !strings.Contains(first, want) {
			t.Errorf("the report of the first call does not say %q: %q", want, first)
		}
	}

	marta.isStillUp()
	marta.says("Decile que llego a las diez")
	marta.hears("Se lo digo")
	marta.isQuiet()
	marta.end()
	w.telegram.next(t, "Ana", "Hablé con Marta")
	second := w.model.once(t, "Outbound call to "+martaNumber).told
	if !strings.Contains(second, "them: Decile que llego a las diez") {
		t.Errorf("Marta's words are not told apart from the user's: %q", second)
	}
	for _, wrong := range []string{ownerNumber, "own phone", "No soy Marta", "not been reported"} {
		if strings.Contains(second, wrong) {
			t.Errorf("the report of the second call says %q: %q", wrong, second)
		}
	}
	w.telegram.nothingMore(t, "Ana")
	w.phones.ringsNobodyElse()
}

// The user calls in and has somebody else called, who is rung while the user
// is still on the line. How it went is written to the user, who has hung up.
func TestTheOwnerCallsInToHaveSomebodyCalled(t *testing.T) {
	callMarta := askedToCall(func(asked) answer { return say("Se lo digo.") })
	w := start(t, setting{noVoice: true}, func(a asked) answer {
		switch {
		case a.says("buen día"):
			return say("Buen día, Ana.")
		case a.says("Outbound call to " + martaNumber):
			return use("message_user", map[string]any{"message": "Hablé con Marta: llega a las diez."})
		}
		return callMarta(a)
	})
	w.telegram.write("buen día")
	w.telegram.next(t, "Ana", "Buen día, Ana")
	owner := w.phones.call(ownerNumber)
	owner.hears(greeting)
	owner.isQuiet()
	before := owner.sounds.Load()
	owner.says("Por favor llamá a Marta y avisale de la cena")
	marta := w.phones.rings(martaNumber)
	// In either order: her opening is rendered while her phone rings.
	first, second := owner.speech.next(t, "one of them", ""), owner.speech.next(t, "the other", "")
	if both := first + second; !strings.Contains(both, "La estoy llamando") || !strings.Contains(both, opening) {
		t.Fatalf("the two of them heard %q", both)
	}
	eventually(t, "the answer to the user", func() bool { return owner.sounds.Load() > before })
	eventually(t, "the opening", func() bool { return marta.sounds.Load() > 0 })
	owner.isQuiet()
	owner.isStillUp()
	owner.end()
	marta.isQuiet()
	marta.says("Decile que llego a las diez")
	marta.hears("Se lo digo")
	marta.isQuiet()
	marta.end()
	w.telegram.next(t, "Ana", "Hablé con Marta: llega a las diez")
	w.phones.ringsNobodyElse()
	if outcome := w.model.once(t, "Outbound call to"); !strings.Contains(outcome.told, "llego a las diez") {
		t.Errorf("what Marta said never reached Ana's Factor: %q", outcome.told)
	}
}

// Talking over an answer stops it at once and is answered instead.
func TestACallerTalksOverAnAnswer(t *testing.T) {
	long := strings.Repeat("Esto sigue y sigue un buen rato más. ", 8)
	w := start(t, setting{noVoice: true}, func(a asked) answer {
		if a.says("contame todo") {
			return say(long)
		}
		return say("Te decía que son las tres.")
	})
	owner := w.phones.call(ownerNumber)
	owner.hears(greeting)
	owner.isQuiet()
	owner.says("Dale, contame todo")
	owner.hears("Esto sigue y sigue")
	time.Sleep(time.Second) // some way into it
	before := owner.cleared.Load()
	owner.says("Pará, decime la hora")
	eventually(t, "Factor going quiet", func() bool { return owner.cleared.Load() > before })
	eventually(t, "the answer to what was said over it", func() bool {
		return owner.speech.count("Te decía que son las tres") == 1
	})
	owner.isStillUp()
}

// A machine that beeps is left a message, and is nobody to talk to.
func TestAnAnsweringMachineIsLeftAMessage(t *testing.T) {
	w := start(t, setting{noVoice: true}, askedToCall(func(asked) answer { return say("¿Hola?") }))
	w.telegram.write("llamá a Marta")
	w.telegram.next(t, "Ana", "La estoy llamando")
	machine := w.phones.rings(martaNumber)
	machine.hears(opening)
	machine.event("call.machine.greeting.ended", map[string]any{"result": "beep_detected"})
	machine.hears(voicemail)
	machine.isHungUp()
	machine.speech.nothingMore(t, "the machine")

	w.telegram.next(t, "Ana", "Hablé con Marta")
	if outcome := w.model.once(t, "Outbound call to"); !strings.Contains(outcome.told, "reached voicemail") {
		t.Errorf("Ana's Factor was told %q", outcome.told)
	}
}

// A scheduled task is no chat to answer in, so what became of the call it
// placed goes where the task reports: the chat it was set up in, wherever the
// user has been since and though a task that runs once is gone by then.
func TestACallAScheduledTaskPlacesIsReported(t *testing.T) {
	w := start(t, setting{}, askedToCall(func(a asked) answer {
		switch {
		case a.says("en un rato"):
			return use("cron", map[string]any{"action": "add", "message": "Ahora sí, llamá a Marta",
				"at": time.Now().Add(3 * time.Second).Format(time.RFC3339)})
		case a.result:
			return say("Dale, en un rato.")
		case a.says("buen día"):
			return say("Buen día, Ana.")
		}
		return say("Se lo digo.")
	}))
	w.telegram.write("en un rato acordate de avisarle a Marta")
	w.telegram.next(t, "Ana", "en un rato")
	w.telegram.next(t, "Ana", "La estoy llamando")
	marta := w.phones.rings(martaNumber)
	marta.hears(opening)
	w.room.says("Factor, buen día")
	w.room.hears("Buen día, Ana")
	marta.isQuiet()
	marta.says("Decile que llego a las diez")
	marta.hears("Se lo digo")
	marta.isQuiet()
	marta.end() // she hangs up
	w.telegram.next(t, "Ana", "Hablé con Marta")
	w.telegram.nothingMore(t, "Ana")
	w.room.nothingMore(t, "the room")
}

// Adding somebody to the list from the chat. A setting written where there is
// none is refused rather than reported as saved, the right one waits for the
// user's yes, and from the next message on they can be called.
func TestSomebodyIsPutOnTheList(t *testing.T) {
	put := func(key string) answer {
		return use("config_set", map[string]any{"key": key, "value": []any{martaNumber}})
	}
	w := start(t, setting{noVoice: true, phone: map[string]any{"allow_call_to": []string{}}},
		func(a asked) answer {
			switch {
			case a.says("agregá a Marta"):
				return put("phone.allow_call_to")
			case a.result && strings.Contains(a.told, `unknown field "phone"`), a.says("sí, dale"):
				return put("channels.phone.allow_call_to")
			case a.result && strings.Contains(a.told, "has to agree"):
				return say("¿Querés que pueda llamar a Marta?")
			case a.result && strings.Contains(a.told, "Set channels.phone.allow_call_to"):
				return say("Listo, pedímelo.")
			}
			return askedToCall(func(asked) answer { return say("¿Hola?") })(a)
		})
	w.telegram.write("agregá a Marta a la gente que podés llamar")
	w.telegram.next(t, "Ana", "¿Querés que pueda llamar a Marta?")
	w.telegram.write("sí, dale")
	w.telegram.next(t, "Ana", "Listo, pedímelo")
	w.telegram.next(t, "Ana", "Config change applied")
	w.canCall()
	w.telegram.write("llamá a Marta")
	w.phones.rings(martaNumber).hears(opening)
}

// A text that the carrier took and did not confirm may be on Marta's phone. It
// is not sent a second time, and the user hears that nobody knows.
func TestATextNobodyConfirmedGoesOutOnce(t *testing.T) {
	w := start(t, setting{noVoice: true}, func(a asked) answer {
		switch {
		case a.says("escribile a Marta"):
			return use("phone_sms", map[string]any{"to": martaNumber, "message": "Llego a las diez"})
		case a.result && strings.Contains(a.told, "may or may not have arrived"):
			return say("No sé si le llegó.")
		}
		return say("¿Cómo?")
	})
	w.telegram.write("escribile a Marta que llego a las diez")
	w.telegram.next(t, "Ana", "No sé si le llegó")
	w.telegram.nothingMore(t, "Ana")
	w.phones.mu.Lock()
	defer w.phones.mu.Unlock()
	if want := martaNumber + ": Llego a las diez"; len(w.phones.texts) != 1 || w.phones.texts[0] != want {
		t.Errorf("the carrier was given %q, want %q once", w.phones.texts, want)
	}
}
