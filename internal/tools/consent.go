package tools

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
)

// Some things wait for the user's word: a deletion outside the workspace, a
// guardrail being taken down, a tool that changed what it says it does. The
// word has to be a yes. For a while any message sent after the question counted,
// so "NO, do not delete that, those are my photos" let the deletion through.
//
// What the user said is read here, in code, and never taken from the model's
// account of it. Reading it wrong is cheap in one direction only: a yes that is
// not recognized costs one more question, so anything mixed, conditional or
// unknown is not a yes.

// reply is what something the user said amounts to.
type reply int

const (
	unanswered reply = iota
	agreed
	refused
)

// A reply is a yes when it holds one and nothing this code does not know: "ok,
// I'll do it myself" and "ya te aviso" each hold a word that is a yes somewhere,
// and neither is one. The lists cover the languages Factor's voices speak most;
// for any other, ask_user with the options Yes and No answers in these words
// whatever the user speaks.
var (
	yesWords = wordSet(`
		yes yeah yep yup yea sure ok okay okey okej alright proceed confirm confirmed agreed approve approved affirmative definitely absolutely certainly
		delete remove erase
		sí si dale claro vale adelante confirmo confirmado hazlo hacelo hágalo hagalo procede procedé autorizo acepto obvio
		borra borrá borrar elimina eliminá eliminar bórralo bórrala bórralos bórralas borralo borrala borralos borralas borrarlo borrarla borrarlos borrarlas
		elimínalo elimínala elimínalos elimínalas eliminalo eliminala eliminalos eliminalas eliminarlo eliminarla eliminarlos eliminarlas
		sim pode prossiga autorizado aceito apaga apague apagar
		oui ouais confirme supprime supprimez efface
		sì certo procedi confermo cancella cancellalo cancellali
		ja jawohl klar einverstanden bestätigt lösche löschen
		akkoord prima verwijder
		tak zgoda dobrze jasne potwierdzam usuń
		да ага конечно хорошо давай ладно подтверждаю можно удаляй удали удалить
		так звісно добре видаляй видали
		evet tamam olur onaylıyorum tabii sil
		japp jepp slett
		kyllä joo
		ano igen
		ναι
		iya boleh setuju silakan hapus
		có được vâng xóa
		हाँ हां जी
		نعم أجل موافق تمام احذف
		כן בסדר`)
	// besideAYes are the words that change nothing about the yes they come with,
	// and are none on their own.
	besideAYes = wordSet(`
		please thanks thank you now then and the it them all of that those these this both everything file files folder folders fine good great perfect oh ah eh um uh
		por favor porfa porfavor gracias muchas todo todos toda todas ahora y el la los las lo eso esos esa esas archivo archivos carpeta carpetas bueno bien listo perfecto genial puedes podés nomás che
		obrigado obrigada tudo isso pasta arquivos
		merci tout tous le les s'il te vous plaît plait
		grazie per favore tutto tutti pure
		bitte danke gerne alles alle sie es
		graag alsjeblieft bedankt hoor
		proszę dziękuję wszystko
		пожалуйста спасибо всё все их это
		будь ласка дякую
		lütfen hepsini teşekkürler
		tack takk
		شكرا תודה`)
	noWords = wordSet(`
		no nope nah not don't dont doesn't never stop wait cancel hold keep leave but except unless later won't wont cannot can't cant shouldn't wouldn't mustn't didn't haven't
		nunca jamás espera esperá cancela cancelá deja dejá déjalo dejalo dejala dejalos dejalas menos salvo excepto pero todavía después
		não nao espere deixa deixe mas exceto depois
		non ne pas jamais attends attendez annule arrête sauf mais
		mai aspetta annulla lascia però ma tranne
		nein nicht kein keine keinen niemals nie warte stopp abbrechen aber außer behalten
		nee niet geen nooit wacht
		nigdy czekaj ale anuluj oprócz
		нет не никогда стой подожди отмена но кроме оставь
		ні
		hayır hayir yok iptal dur bekle ama
		nej nei inte ikke aldrig vänta vent men
		ei älä nem
		όχι οχι μη μην δεν
		tidak jangan bukan
		không đừng
		नहीं मत
		لا ليس توقف
		לא אל
		if only when solo sólo cuando só quando seulement quand soltanto nur wenn falls alleen als tylko jeśli gdy только если когда
		sadece eğer endast bara om kun hvis vain jos`)  // the last two lines: a yes to part of it, or on a condition

	// yesPhrases are a yes as a whole, whatever their words are apart.
	yesPhrases = phrases(`
		go ahead, do it, do that, please do, go for it, of course, you can, you may, i agree, i'm sure, i am sure, sounds good, that's fine, that's ok, that's okay, that's right
		let's do it, take it, take them, turn it off, turn it on, turn them off, turn them on
		de acuerdo, está bien, esta bien, por supuesto, claro que sí, claro que si, de una, estoy seguro, estoy segura
		tudo bem, com certeza, d'accord, vas y, allez y, bien sûr, c'est bon, va bene, d'accordo
		mach das, mach es, doe maar, ga je gang, ta bort, đồng ý`)
	// harmlessNo are the refusal words that refuse nothing.
	harmlessNo = regexp.MustCompile(`\b(no problem|no worries|not a problem|no hay problema|sin problema|no pasa nada|não tem problema|sem problema|pas de problème|kein problem|nessun problema)`)
	yesEmoji   = regexp.MustCompile(`[👍✅👌]`)

	// Languages written without spaces run their words together, so a word there
	// has to be made of these from end to end, with a yes among them: 你好 is a
	// greeting that holds the yes 好, and 좋아해요 is "I like them". A refusal is
	// matched anywhere in the text, as is the one in a Korean ending.
	yesParts = regexp.MustCompile(`^(` + besideParts + `)*(好|可以|是|同意|确认|確認|行|删除?|刪除?|` +
		`はい|うん|了解|お願い|いいよ|削除|` +
		`네|예|응|그래요?|좋아요?|동의(해요?|합니다)?|삭제(해요?|해주세요|하세요)?|지워(요|주세요)?|` +
		`ใช่|ตกลง|โอเค|ได้|ลบ)(` + besideParts + `|好|可以|是|删除?|刪除?|ลบ|ได้)*$`)
	noParts = []string{"👎", "❌", "🚫", "不", "别", "別", "没", "沒", "勿", "取消", "等一", "いいえ", "いや", "だめ", "ダメ", "やめ", "ない", "待っ", "아니", "안 ", "지마", "지 마", "말아", "취소", "ไม่", "อย่า"}
)

// besideParts are besideAYes for the languages yesParts reads.
const besideParts = `的|啊|吧|请|請|します|です|して|ください|ครับ|ค่ะ|เลย`

func wordSet(list string) map[string]bool {
	set := map[string]bool{}
	for _, word := range strings.Fields(list) {
		set[word] = true
	}
	return set
}

// phrases replaces each phrase of a comma-separated list by "yes", in a text
// spaced has laid out.
func phrases(list string) *strings.Replacer {
	var pairs []string
	for _, phrase := range strings.FieldsFunc(list, func(r rune) bool { return r == ',' || r == '\n' }) {
		if words := strings.Fields(phrase); len(words) > 0 {
			pairs = append(pairs, spaced(words), " yes ")
		}
	}
	return strings.NewReplacer(pairs...)
}

// spaced gives every word a space of its own on both sides, so that a phrase is
// found only where whole words make it, and next to another one too.
func spaced(words []string) string { return " " + strings.Join(words, "  ") + " " }

// emojiVariants are the skin tones and presentation marks an emoji may carry.
var emojiVariants = regexp.MustCompile(`[\x{1F3FB}-\x{1F3FF}\x{FE0E}\x{FE0F}]`)

// readReply reads whether the user agreed to something. Any word of refusal
// outweighs a yes, a message that asks something ("ok, what would that free?")
// has not settled it yet, and neither has one that says anything besides.
func readReply(said string) reply {
	answer, _ := read(said)
	return answer
}

// Corrects reports whether what the user said while a turn ran may be about how
// it goes. A question, a yes and a thank-you are not: "y?" asks for the answer.
func Corrects(said string) bool {
	answer, more := read(said)
	return answer == refused || more
}

// read is readReply, and whether the message says something this code does not
// know, without asking it.
func read(said string) (answer reply, more bool) {
	said = strings.ToLower(strings.ReplaceAll(said, "’", "'"))
	said = yesEmoji.ReplaceAllString(emojiVariants.ReplaceAllString(said, ""), " yes ")
	said = harmlessNo.ReplaceAllString(said, "yes")
	words := strings.FieldsFunc(said, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r) && r != '\''
	})
	if slices.ContainsFunc(words, func(word string) bool { return noWords[word] }) || containsAny(said, noParts) || saysIf(words) {
		return refused, false
	}
	if strings.ContainsAny(said, "?？؟") {
		return unanswered, false
	}
	for _, word := range strings.Fields(yesPhrases.Replace(spaced(words))) {
		switch {
		case yesWords[word] || yesParts.MatchString(word):
			answer = agreed
		case !besideAYes[word]:
			return unanswered, true
		}
	}
	return answer, false
}

// saysIf tells the "si" that means if, in Spanish, French and Italian, from the
// yes typed without its accent: a condition goes on, a yes stops there or is
// followed by another.
func saysIf(words []string) bool {
	at := slices.Index(words, "si")
	return at >= 0 && at+1 < len(words) && !yesWords[words[at+1]] && !slices.Contains([]string{"por", "gracias", "please"}, words[at+1])
}

func containsAny(text string, parts []string) bool {
	for _, part := range parts {
		if strings.Contains(text, part) {
			return true
		}
	}
	return false
}

// agreementLasts is how long the user's word covers what they were told.
const agreementLasts = 10 * time.Minute

// Agreements is what each conversation has been told waits for the user's word,
// and what they have agreed to since. A target is spelled as exactly as what it
// covers, and a yes answers the last thing asked before it: "delete the
// downloads?" gets no guardrail taken down that was refused before it. One is
// shared by every tool that asks, since the user hears one conversation.
type Agreements struct {
	mu    sync.Mutex
	asked map[string]map[string]time.Time
	given map[string]map[string]bool
}

// NewAgreements starts with nothing asked.
func NewAgreements() *Agreements {
	return &Agreements{asked: map[string]map[string]time.Time{}, given: map[string]map[string]bool{}}
}

// Waiting is which of targets the user has yet to agree to. Those count as told
// from here on, since the refusal that follows is what has the model tell the
// user. A no takes back an earlier yes, and what comes after it has to be asked
// again.
func (a *Agreements) Waiting(ctx context.Context, targets ...string) []string {
	session := ToolContextFrom(ctx).SessionKey
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.asked[session] == nil {
		a.asked[session], a.given[session] = map[string]time.Time{}, map[string]bool{}
	}
	asked, given := a.asked[session], a.given[session]
	now, answer := time.Now(), lastAnswer(ctx)
	var question time.Time // the last one before the answer
	for target, at := range asked {
		if now.Sub(at) > agreementLasts {
			delete(asked, target)
			delete(given, target)
		} else if at.Before(answer.at) && at.After(question) {
			question = at
		}
	}
	var left []string
	for _, target := range targets {
		at, known := asked[target]
		answered := known && at.Before(answer.at)
		if answered && answer.reply == agreed && at.Equal(question) {
			given[target] = true
		}
		if answered && answer.reply == refused {
			delete(given, target)
		}
		if !given[target] {
			asked[target] = now
			left = append(left, target)
		}
	}
	return left
}

// Spend uses up the user's yes to targets, for what has to be asked again the
// next time.
func (a *Agreements) Spend(ctx context.Context, targets ...string) {
	session := ToolContextFrom(ctx).SessionKey
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, target := range targets {
		delete(a.asked[session], target)
		delete(a.given[session], target)
	}
}

// CanAsk reports whether the turn on ctx has a user to put a question to: one
// has spoken to it.
func CanAsk(ctx context.Context) bool { return !HeardAt(ctx).IsZero() }

// OnlyAYes tells the model what counts as the user's agreement.
const OnlyAYes = "Only a plain yes from the user counts, and only to the last thing you were refused: one with a condition does not, nor one in a message that says something else besides. " +
	"If they agreed in words that were not recognized, ask with ask_user and the options Yes and No"
