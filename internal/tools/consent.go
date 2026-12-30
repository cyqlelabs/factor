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

// Languages written with spaces are matched by word. The list covers the
// languages Factor's voices speak most; for any other, ask_user with the
// options Yes and No answers in these words whatever the user speaks.
var (
	yesWords = wordSet(`
		yes yeah yep yup yea sure ok okay okey okej alright proceed confirm confirmed agreed approve approved affirmative definitely absolutely certainly
		sí si dale claro vale adelante confirmo confirmado hazlo hacelo hágalo hagalo procede procedé autorizo acepto
		bórralo bórrala bórralos bórralas borralo borrala borralos borralas elimínalo elimínala elimínalos elimínalas eliminalo eliminala eliminalos eliminalas
		sim pode prossiga autorizado aceito
		oui ouais confirme
		sì certo procedi confermo
		ja jawohl klar einverstanden bestätigt
		akkoord prima
		tak zgoda dobrze jasne potwierdzam
		да ага конечно хорошо давай ладно подтверждаю
		так звісно добре
		evet tamam olur onaylıyorum tabii
		japp jepp jo
		kyllä joo
		ano igen
		ναι
		ya iya boleh setuju silakan
		có được vâng
		हाँ हां जी
		نعم أجل موافق تمام
		כן בסדר
		👍 ✅ 👌`)
	noWords = wordSet(`
		no nope nah not don't dont doesn't never stop wait cancel hold keep leave but except unless later won't cannot can't shouldn't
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
		👎 ❌ 🚫
		if only when solo sólo cuando só quando seulement quand soltanto nur wenn falls alleen als tylko jeśli gdy только если когда
		sadece eğer endast bara om kun hvis vain jos`)  // the last two lines: a yes to part of it, or on a condition

	yesPhrases = []string{
		"go ahead", "do it", "go for it", "delete it", "delete them", "delete that", "delete those", "delete both", "delete all",
		"remove it", "remove them", "remove that", "remove those", "remove both", "remove all",
		"de acuerdo", "está bien", "esta bien", "por supuesto", "tudo bem", "com certeza", "d'accord", "vas y", "allez y", "bien sûr", "c'est bon",
		"va bene", "d'accordo", "mach das", "mach es", "doe maar", "ga je gang", "đồng ý",
	}
	// harmlessNo are the refusal words that refuse nothing.
	harmlessNo = regexp.MustCompile(`\b(no problem|no worries|not a problem|no hay problema|sin problema|no pasa nada|não tem problema|sem problema|pas de problème|kein problem|nessun problema)`)

	// Languages written without spaces, and Korean, whose endings carry the
	// refusal, are matched anywhere in the text.
	yesParts = []string{"好", "可以", "是的", "同意", "确认", "確認", "行吧", "はい", "うん", "了解", "お願い", "いいよ", "네", "예", "응", "그래", "좋아", "동의", "ใช่", "ตกลง", "โอเค"}
	noParts  = []string{"不", "别", "別", "没", "沒", "勿", "取消", "等一", "いいえ", "いや", "だめ", "ダメ", "やめ", "ない", "待っ", "아니", "안 ", "지마", "지 마", "말아", "취소", "ไม่", "อย่า"}
)

func wordSet(list string) map[string]bool {
	set := map[string]bool{}
	for _, word := range strings.Fields(list) {
		set[word] = true
	}
	return set
}

// emojiVariants are the skin tones and presentation marks an emoji may carry.
var emojiVariants = regexp.MustCompile(`[\x{1F3FB}-\x{1F3FF}\x{FE0E}\x{FE0F}]`)

// readReply reads whether the user agreed to something. Any word of refusal
// outweighs a yes, and a message that asks something ("ok, what would that
// free?") has not settled it yet.
func readReply(said string) reply {
	said = strings.ToLower(strings.ReplaceAll(said, "’", "'"))
	said = harmlessNo.ReplaceAllString(emojiVariants.ReplaceAllString(said, ""), "yes")
	words := strings.FieldsFunc(said, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r) && !unicode.IsSymbol(r) && r != '\''
	})
	if slices.ContainsFunc(words, func(word string) bool { return noWords[word] }) || containsAny(said, noParts) || saysIf(words) {
		return refused
	}
	if strings.ContainsAny(said, "?？؟") {
		return unanswered
	}
	spaced := " " + strings.Join(words, " ") + " "
	if slices.ContainsFunc(words, func(word string) bool { return yesWords[word] }) || containsAny(said, yesParts) ||
		slices.ContainsFunc(yesPhrases, func(phrase string) bool { return strings.Contains(spaced, " "+phrase+" ") }) {
		return agreed
	}
	return unanswered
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
// covers: a yes to one is no yes to another.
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
	for target, at := range asked {
		if time.Since(at) > agreementLasts {
			delete(asked, target)
			delete(given, target)
		}
	}
	var left []string
	for _, target := range targets {
		at, known := asked[target]
		answer := unanswered
		if known {
			answer = answeredSince(ctx, at)
		}
		switch {
		case !known || answer == refused:
			asked[target] = time.Now()
			delete(given, target)
		case answer == agreed:
			given[target] = true
		}
		if !given[target] {
			left = append(left, target)
		}
	}
	return left
}

// CanAsk reports whether the turn on ctx has a user to put a question to: one
// has spoken to it.
func CanAsk(ctx context.Context) bool { return !HeardAt(ctx).IsZero() }

// OnlyAYes tells the model what counts as the user's agreement.
const OnlyAYes = "Only a clear yes from the user counts, and a yes with a condition does not. " +
	"If they agreed in words that were not recognized, ask with ask_user and the options Yes and No"
