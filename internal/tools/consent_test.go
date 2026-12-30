package tools

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestOnlyAClearYesIsAnAgreement(t *testing.T) {
	for want, said := range map[reply][]string{
		agreed: {
			"yes", "Yes.", "ok", "OK, go ahead", "sure, do it", "Delete them", "no problem, go ahead",
			"sí, dale", "Sí", "dale", "borralos", "Está bien", "no hay problema", "sim, pode", "oui, vas-y", "D’accord",
			"va bene", "ja, mach das", "si", "si, dale", "Si por favor", "tak", "да, удаляй", "evet", "好的", "可以", "はい、お願いします", "네", "ใช่", "نعم", "👍", "👍🏽", "✅️",
			"yes, delete all of them please", "ok, go ahead and delete it", "Yes, I'm sure", "ok 👍", "sí, podés borrarlos todos", "claro que sí", "dale, gracias", "sì, grazie", "좋아요", "请删除",
		},
		refused: {
			"no", "NO, do not delete that, those are my photos", "don't", "Don’t touch it", "I wouldn't delete them", "you cant delete those", "you mustn't delete that", "wait", "stop",
			"yes, but not the photos", "yes except the second one", "ok, later", "yes, only the first one", "yes if it is old", "ok when you finish",
			"si es viejo, borralo", "dale, si no lo usa nadie", "sí, solo el primero", "oui, si c'est vieux", "ja, wenn es alt ist", "no, dejalo", "sí, pero esperá", "dejalos",
			"não", "non merci", "nein", "ja, aber nicht das", "нет", "hayır", "不要", "不可以", "いいえ", "아니요", "ไม่", "لا", "👎",
		},
		unanswered: {
			"", "what is in there?", "is that ok?", "ok, what would that free?", "¿sí?", "how big is it", "play some music", "gracias", "可以吗？",
			"ok, I'll do it myself", "make sure there is a backup first", "let me confirm with Ana", "ok, forget it", "yes, and the photos of 2019 too", "thanks", "listo",
			"ya te aviso", "ya lo reviso yo", "vale la pena guardarlas", "dale una mirada primero", "te confirmo mañana", "prima fammi vedere", "давай позже", "ellers tak",
			"你好，今天天气怎么样", "好像很大", "그래서 뭐가 들어 있는데", "예전 사진", "좋아해요", "요", "的",
			"those are definitely my wedding photos", "No worries, I'll do it myself", "ya te dije que son las fotos de mi boda", "eso ya lo usa el programa de fotos",
			"最好留着", "tak usah", "[voice call you initiated: confirm deleting the old photos]\nHola, dígame",
		},
	} {
		for _, words := range said {
			if got := readReply(words); got != want {
				t.Errorf("%q read as %d, want %d", words, got, want)
			}
		}
	}
}

func TestANoIsNotAnAgreement(t *testing.T) {
	g, _, workspace := deleteWorld(t)
	ctx, heard := spokenTo("telegram:7")
	refusedNow := func(when string) {
		t.Helper()
		if err := g.Check(ctx, "rm -r ~/photos", workspace); err == nil || !strings.Contains(err.Error(), "has to agree") {
			t.Fatalf("%s: %v", when, err)
		}
		time.Sleep(time.Millisecond)
	}
	refusedNow("before anybody was asked")
	heard.Mark("NO, do not delete that, those are my photos")
	refusedNow("after a no")
	heard.Mark("what's the weather like")
	refusedNow("after a message about something else")

	heard.Mark("sí, dale")
	if err := g.Check(ctx, "rm -r ~/photos", workspace); err != nil {
		t.Fatalf("after a yes: %v", err)
	}
	heard.Mark("and check the disk afterwards")
	if err := g.Check(ctx, "rm -r ~/photos", workspace); err != nil {
		t.Fatalf("a message about something else took the yes back: %v", err)
	}
	time.Sleep(time.Millisecond)
	heard.Mark("no, stop")
	refusedNow("after the yes was taken back")
}

// The yes that counts is one said after the question, wherever the no was.
func TestAYesFromBeforeTheQuestionDoesNotCount(t *testing.T) {
	a := NewAgreements()
	ctx, heard := spokenTo("telegram:7")
	heard.Mark("yes")
	time.Sleep(time.Millisecond)
	if left := a.Waiting(ctx, "x", "y"); !slices.Equal(left, []string{"x", "y"}) {
		t.Fatalf("waiting = %v", left)
	}
	time.Sleep(time.Millisecond)
	heard.Mark("yes")
	if left := a.Waiting(ctx, "x", "z"); !slices.Equal(left, []string{"z"}) {
		t.Fatalf("waiting = %v: a yes covers what was asked and nothing else", left)
	}
}

// The user hears one question at a time, whatever was refused before it.
func TestAYesAnswersOnlyTheLastQuestion(t *testing.T) {
	a := NewAgreements()
	ctx, heard := spokenTo("telegram:7")
	for _, target := range []string{"photos", "the deny patterns", "downloads"} {
		a.Waiting(ctx, target)
		time.Sleep(time.Millisecond)
	}
	heard.Mark("yes")
	for target, waits := range map[string]bool{"photos": true, "the deny patterns": true, "downloads": false} {
		if left := a.Waiting(ctx, target); len(left) > 0 != waits {
			t.Errorf("%s: waiting = %v", target, left)
		}
	}
	if left := a.Waiting(ctx, "downloads"); len(left) > 0 {
		t.Error("the yes did not outlive its first use")
	}
	a.Spend(ctx, "downloads")
	if left := a.Waiting(ctx, "downloads"); len(left) == 0 {
		t.Error("a yes that was used up still counts")
	}
}

func TestWhatMayBeACorrection(t *testing.T) {
	for said, want := range map[string]bool{
		"no, take them from the export": true, "use the other file": true, "¿por qué no usás el export?": true,
		"y?": false, "how is it going?": false, "thanks": false, "ok 👍": false, "dale, gracias": false, "": false,
	} {
		if Corrects(said) != want {
			t.Errorf("Corrects(%q) = %v", said, !want)
		}
	}
}

func TestAFileNamedToBeKeptIsNotDeleted(t *testing.T) {
	g, _, workspace := deleteWorld(t)
	ctx, heard := spokenTo("telegram:7")
	heard.Mark("do not touch old.log")
	if err := g.Check(ctx, "rm ~/old.log", workspace); err == nil {
		t.Error("a file the user asked to keep went because they had named it")
	}
}

func TestNobodyToAskIsKnown(t *testing.T) {
	if CanAsk(context.Background()) {
		t.Error("a turn nobody has spoken to has somebody to ask")
	}
	if ctx, _ := spokenTo("cli:x"); !CanAsk(ctx) {
		t.Error("a turn the user has spoken to has nobody to ask")
	}
}
