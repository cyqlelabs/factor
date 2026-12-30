//go:build e2e && linux

package e2e

import (
	"strings"
	"testing"
	"time"
)

// theRoomsApology is the same for whoever is at the microphone.
var theRoomsApology = []string{"algo salió mal aquí", "¿Me lo repites?"}

// Asked aloud, answered aloud, by a Factor that knows whose it is.
func TestTheRoomIsAnswered(t *testing.T) {
	w := start(t, setting{noPhone: true}, func(a asked) answer {
		if a.says("a qué hora") {
			return say("La cena es a las nueve.")
		}
		return say("De nada.")
	})
	w.room.says("¿A ver, a qué hora es la cena?")
	w.room.hears("La cena es a las nueve")
	w.room.isQuiet()
	w.room.says("Gracias")
	w.room.hears("De nada")
	w.room.isQuiet()
	w.room.nothingMore(t, "the room")

	heard := w.model.once(t, "a qué hora")
	if !strings.Contains(heard.context, aboutTheUser) || !heard.mayUse("exec") {
		t.Errorf("the owner of the microphone was not taken for the user; tools %q", heard.tools)
	}
}

// One failure costs one apology, and the next sentence is answered.
func TestTheRoomOutlivesAFailure(t *testing.T) {
	failed := false
	w := start(t, setting{noPhone: true}, func(a asked) answer {
		if a.says("primera") && !failed {
			failed = true
			return broken
		}
		return say("Ahora sí te escucho.")
	})
	w.room.says("Esta es la primera pregunta")
	w.room.hears(theRoomsApology...)
	w.room.isQuiet()
	w.room.says("Esta es la segunda")
	w.room.hears("Ahora sí")
	w.room.isQuiet()
	w.room.nothingMore(t, "the room")
}

// Behind a wake word, what is not said to Factor is not for it.
func TestTheWakeWord(t *testing.T) {
	w := start(t, setting{noPhone: true, voice: map[string]any{"activation": "wake-word", "wake_word": "Factor"}},
		func(asked) answer { return say("Son las tres de la tarde.") })
	w.room.saysAside("Che, ¿viste a tu hermana?")
	w.room.says("Factor, ¿qué hora es?")
	w.room.hears("Son las tres")
	w.room.nothingMore(t, "the room")
	if n := len(w.model.when("tu hermana")); n != 0 {
		t.Errorf("a sentence nobody said to Factor asked the model %d times", n)
	}
}

// Talking over an answer stops it and is answered instead.
func TestTheRoomTalksOverAnAnswer(t *testing.T) {
	long := strings.TrimSpace(strings.Repeat("Esto sigue y sigue un buen rato más. ", 12))
	w := start(t, setting{noPhone: true}, func(a asked) answer {
		if a.says("contame todo") {
			return say(long)
		}
		return say("Te decía que son las tres.")
	})
	w.room.says("Dale, contame todo")
	w.room.hears("Esto sigue y sigue")
	time.Sleep(time.Second)
	before := w.room.pieces.Load()
	w.room.says("Pará, decime la hora")
	eventually(t, "the answer to what was said over it", func() bool {
		return w.room.count("Te decía que son las tres") == 1
	})
	w.room.isQuiet()
	sounded := time.Duration(w.room.pieces.Load()-before) * 50 * time.Millisecond
	if whole := saidIn(long); sounded > whole/2 {
		t.Errorf("the speakers went on for %s of a %s answer that was talked over", sounded, whole)
	}
}

// Factor's own voice comes back through the microphone, and is not the user.
func TestTheRoomEchoes(t *testing.T) {
	dinner := "La cena es a las nueve en la casa de tu hermana y hay que llevar el postre."
	w := start(t, setting{noPhone: true}, func(a asked) answer {
		if a.says("Gracias") {
			return say("De nada.")
		}
		return say(dinner)
	})
	w.room.says("¿A qué hora es la cena?")
	w.room.hears(dinner)
	w.room.saysAside(dinner) // the speakers, as the microphone hears them
	w.room.isQuiet()
	w.room.says("Gracias")
	w.room.hears("De nada")
	w.room.nothingMore(t, "the room")
	if n := len(w.model.when(dinner)); n != 0 {
		t.Errorf("Factor answered itself %d times", n)
	}
}

// A call asked for aloud is reported aloud.
func TestACallAskedForInTheRoom(t *testing.T) {
	w := start(t, setting{}, askedToCall(func(asked) answer { return say("Se lo digo.") }))
	w.room.says("Factor, llamá a Marta")
	w.room.hears("La estoy llamando")
	marta := w.phones.rings(martaNumber)
	marta.hears(opening)
	marta.isQuiet()
	marta.says("Decile que llego a las diez")
	marta.hears("Se lo digo")
	marta.isQuiet()
	marta.end()
	w.room.hears("Hablé con Marta")
	marta.speech.nothingMore(t, "Marta")
}
