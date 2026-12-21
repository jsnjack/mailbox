package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jsnjack/mailbox/internal/logging"
)

// Assistant builds task-specific prompts on top of a Provider. The provider is
// swappable at runtime (SetProvider), so Preferences changes apply to a live
// Assistant without a restart. The Assistant owns the session-cumulative AI
// counters (requests, transferred-bytes baseline) so the status bar's numbers
// survive a provider swap instead of resetting with the new provider object.
type Assistant struct {
	mu   sync.RWMutex
	p    Provider
	lang string // language the AI speaks to the user in ("" = English, LanguageMatch = the mail's own)

	reqs            atomic.Int64 // AI requests issued this session
	baseIn, baseOut atomic.Int64 // bytes from providers swapped out earlier

	servedMu      sync.Mutex
	lastServed    string // model the previous request committed to
	onModelChange func(prev, cur string)
}

// NewAssistant wraps a provider.
func NewAssistant(p Provider) *Assistant { return &Assistant{p: p} }

// SetProvider swaps the underlying provider. In-flight requests finish on the
// provider they started with; new requests use p. The outgoing provider's byte
// counters roll into the session baseline so cumulative stats keep counting.
func (a *Assistant) SetProvider(p Provider) {
	a.mu.Lock()
	if r, ok := a.p.(interface{ transfer() (int64, int64) }); ok {
		in, out := r.transfer()
		a.baseIn.Add(in)
		a.baseOut.Add(out)
	}
	a.p = p
	a.mu.Unlock()
	logging.Trace("ai: provider swapped", "provider", p.Name())
}

func (a *Assistant) provider() Provider {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.p
}

const (
	// DefaultLanguage is the language the AI addresses the user in unless they
	// pick another: an inbox in four languages still reads as one inbox, and a
	// summary exists to be skimmed, not to be faithful to the original.
	DefaultLanguage = "English"
	// LanguageMatch is the language value meaning "follow the mail's own
	// language" instead of a fixed one.
	LanguageMatch = "match"
)

// SetLanguage sets the language the AI speaks to the user in: a language name as
// the model should read it ("English", "Portuguese"), "" for the default, or
// LanguageMatch to follow each mail. Like SetProvider it applies to a live
// Assistant, so a Preferences change needs no restart.
//
// It reaches every op that tells the user something *about* their mail — the
// thread summary, the per-message gist, the phishing verdict and its reasons,
// the reason on a suggested snooze time (and, via the UI reading Language(), the
// Translate action's target) — and the replies drafted for the user (DraftReply,
// SmartReplies). A reply in the user's language is one they can check before
// sending, and a local model writes it better; Refine translates it when the
// correspondent should get their own language. Ops that rework text the user
// wrote (refine, proofread, subject) keep that text's language, and DraftNew
// follows the language of the user's instruction.
func (a *Assistant) SetLanguage(lang string) {
	lang = strings.TrimSpace(lang)
	a.mu.Lock()
	prev := a.lang
	a.lang = lang
	a.mu.Unlock()
	logging.Trace("ai: language", "lang", lang, "prev", prev)
}

// Language reports the language the AI addresses the user in — DefaultLanguage
// when unset, or LanguageMatch.
func (a *Assistant) Language() string {
	a.mu.RLock()
	lang := a.lang
	a.mu.RUnlock()
	if lang == "" {
		return DefaultLanguage
	}
	return lang
}

// languageClause is the sentence a prompt carries to name the language its
// answer must be in. what names the answer the op produces ("summary", "verdict
// and reasons") and subject what that prompt calls the mail ("email", "thread"),
// so the instruction reads as one sentence with the rest of it.
func (a *Assistant) languageClause(what, subject string) string {
	if lang := a.Language(); lang != LanguageMatch {
		return "Always write the " + what + " in " + lang + ", even when the " + subject + " is in another language. "
	}
	return "Write the " + what + " in the same language as the " + subject + ". "
}

// languagePhrase is the same instruction where a whole sentence doesn't fit — a
// parenthetical inside a strict output format, say.
func (a *Assistant) languagePhrase(subject string) string {
	if lang := a.Language(); lang != LanguageMatch {
		return "in " + lang
	}
	return "in the " + subject + "'s language"
}

// stream is the single gate every Assistant op calls through: it counts the
// request (for the status bar's session stats) and dispatches with options.
func (a *Assistant) stream(ctx context.Context, system string, msgs []Msg, opts ...Options) (<-chan Chunk, error) {
	a.reqs.Add(1)
	o := Options{}
	if len(opts) > 0 {
		o = opts[0]
	}
	ch, err := streamWith(a.provider(), ctx, system, msgs, o)
	if err == nil {
		a.noteServedModel()
	}
	return ch, err
}

// noteServedModel tracks which model the request that just committed was served
// by, firing the model-change callback when it differs from the previous
// request's — a failover chain falling back or recovering, or a live settings
// swap taking effect.
func (a *Assistant) noteServedModel() {
	model, _ := a.ModelStatus()
	if model == "" {
		return
	}
	a.servedMu.Lock()
	prev := a.lastServed
	a.lastServed = model
	cb := a.onModelChange
	a.servedMu.Unlock()
	if model == prev || cb == nil {
		return
	}
	logging.Trace("ai: serving model changed", "prev", prev, "model", model)
	cb(prev, model)
}

// SetOnModelChange registers cb, called whenever a request commits to a
// different model than the one before (prev is "" for the session's first
// request). cb runs on the requesting goroutine, so it must not block.
func (a *Assistant) SetOnModelChange(cb func(prev, cur string)) {
	a.servedMu.Lock()
	a.onModelChange = cb
	a.servedMu.Unlock()
}

// ModelStatus reports the model currently serving requests ("model", or
// "model @ host" in a failover chain) and whether it is a fallback — a chain
// entry other than the primary. Before any request it names the primary.
func (a *Assistant) ModelStatus() (model string, fallback bool) {
	switch p := a.provider().(type) {
	case interface{ activeModelInfo() (string, bool) }:
		return p.activeModelInfo()
	case interface{ activeModel() string }:
		return p.activeModel(), false
	}
	return "", false
}

// Requests returns how many AI requests this session has issued.
func (a *Assistant) Requests() int64 { return a.reqs.Load() }

// ProviderName returns the underlying provider's name.
func (a *Assistant) ProviderName() string { return a.provider().Name() }

// ActiveModel names the model that served the most recent request: the
// configured model, or — with a failover chain — whichever entry the last
// request committed to ("model @ host"), so activity logging can show when the
// chain fell back. Best-effort under concurrency: overlapping requests read the
// latest commit, which only differs mid-failover.
func (a *Assistant) ActiveModel() string {
	if p, ok := a.provider().(interface{ activeModel() string }); ok {
		return p.activeModel()
	}
	return ""
}

// ShortModel reduces a model label to a compact, deterministic log form: the
// bare model name (any " @ host" suffix dropped); a long name keeps its first
// 10 and last 5 runes around an ellipsis, so the distinctive tail (a version
// or quant suffix like "Q5_K_M") survives. The same model always renders the
// same.
func ShortModel(s string) string {
	if i := strings.Index(s, " @ "); i >= 0 {
		s = s[:i]
	}
	const head, tail = 10, 5
	r := []rune(s)
	if len(r) <= head+tail+1 { // truncating wouldn't shorten it
		return s
	}
	return string(r[:head]) + "…" + string(r[len(r)-tail:])
}

// TranslateSegments translates each text snippet into targetLang and returns one
// translation per input segment, positionally — empty where the model gave no
// answer for that segment, which the caller renders as the original text. It
// sends only the text, never the surrounding markup, so the model generates a
// small fraction of the tokens it would for whole-HTML translation — far faster.
// The caller reinserts the results into the original markup, preserving styling.
//
// The request names each snippet by index (a JSON object, not an array), because
// a positional reply cannot be trusted at length: models quietly merge snippets
// on a longer body — 71 snippets measured back as 57 — and a reply short by one
// shifts every later translation onto the wrong paragraph, which reads as fluent
// prose attached to the wrong text. A key belongs to its snippet, so a dropped or
// duplicated one costs only itself. An array reply is still accepted, for a model
// that answers in the older shape.
func (a *Assistant) TranslateSegments(ctx context.Context, segments []string, targetLang string) ([]string, error) {
	start := time.Now()
	logging.Trace("ai: translate segments", "op", "TranslateSegments", "provider", a.provider().Name(),
		"lang", targetLang, "segments", len(segments))
	payload, err := keyedSegments(segments)
	if err != nil {
		return nil, fmt.Errorf("encode segments: %w", err)
	}
	system := "You are a translation engine. The user message is a JSON object mapping an index to a text " +
		"snippet from an email. Translate each snippet into " + targetLang + " and reply with ONLY a JSON " +
		"object with exactly the same keys, where each value is the translation of the snippet with that " +
		"key. Never add, drop, merge, or split keys: one key in, the same key out, even if a snippet is " +
		"long or contains line breaks. Leave snippets that are URLs, email addresses, numbers, or pure " +
		"symbols unchanged. No commentary and no code fences."
	ch, err := a.stream(ctx, system, []Msg{{Role: RoleUser, Content: payload}})
	if err != nil {
		logging.Trace("ai: translate segments failed", "op", "TranslateSegments", "err", err)
		return nil, err
	}
	var b strings.Builder
	for c := range ch {
		if c.Err != nil {
			logging.Trace("ai: translate segments failed", "op", "TranslateSegments", "err", c.Err)
			return nil, c.Err
		}
		b.WriteString(c.Text)
	}
	out, missing, err := parseKeyedSegments(b.String(), len(segments))
	if err != nil {
		// A model that ignored the keyed shape and answered with an array, or with
		// a bare string for a lone snippet ("Hola"), is still usable.
		out, err = parseTranslatedSegments(b.String())
		if err != nil && len(segments) == 1 {
			if v := stripScalar(b.String()); v != "" {
				out, err = []string{v}, nil
			}
		}
		if err == nil {
			logging.Trace("ai: translate segments array reply", "op", "TranslateSegments",
				"results", len(out), "segments", len(segments))
		}
	}
	logging.Trace("ai: translate segments done", "op", "TranslateSegments",
		"bytes", b.Len(), "results", len(out), "missing", missing, "dur", time.Since(start), "err", err)
	return out, err
}

// keyedSegments encodes segments as a JSON object keyed by index, in numeric
// order (marshalling a map would order the keys as strings — 1, 10, 11, 2 — which
// is valid but reads as scrambled in a trace and to the model).
func keyedSegments(segments []string) (string, error) {
	var b strings.Builder
	b.WriteByte('{')
	for i, s := range segments {
		if i > 0 {
			b.WriteByte(',')
		}
		v, err := json.Marshal(s)
		if err != nil {
			return "", err
		}
		b.WriteString(`"` + strconv.Itoa(i) + `":`)
		b.Write(v)
	}
	b.WriteByte('}')
	return b.String(), nil
}

// parseKeyedSegments reads an index-keyed reply into n positional translations,
// leaving a segment the model didn't answer for empty (the caller keeps its
// original text). It also reports how many were missing. An error means the reply
// wasn't a usable keyed object at all, so the caller can try another shape.
func parseKeyedSegments(raw string, n int) ([]string, int, error) {
	obj := firstJSONValue(raw, '{', '}')
	if obj == "" {
		return nil, 0, fmt.Errorf("no JSON object in reply")
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(obj), &m); err != nil {
		return nil, 0, fmt.Errorf("parse object: %w", err)
	}
	out := make([]string, n)
	missing := 0
	for i := range out {
		v, ok := m[strconv.Itoa(i)]
		if !ok {
			missing++
			continue
		}
		var s string
		if err := json.Unmarshal(v, &s); err != nil {
			// A snippet that was pure digits can come back as a JSON number rather
			// than a string; take it verbatim instead of dropping the whole reply.
			s = strings.Trim(string(v), `"`)
		}
		if strings.TrimSpace(s) == "" {
			missing++
		}
		out[i] = s
	}
	if missing == n {
		return nil, missing, fmt.Errorf("no indexed translations in reply")
	}
	return out, missing, nil
}

// parseTranslatedSegments extracts a JSON array of strings from a model reply,
// tolerating code fences or surrounding prose by salvaging the outermost array.
func parseTranslatedSegments(raw string) ([]string, error) {
	arr := firstJSONArray(raw)
	if arr == "" {
		return nil, fmt.Errorf("no JSON array in reply")
	}
	var out []string
	if err := json.Unmarshal([]byte(arr), &out); err != nil {
		return nil, fmt.Errorf("parse array: %w", err)
	}
	return out, nil
}

// firstJSONArray returns the first balanced [...] substring of s.
func firstJSONArray(s string) string { return firstJSONValue(s, '[', ']') }

// firstJSONValue returns the first balanced open…close substring of s, tracking
// string literals so brackets or braces inside strings don't confuse the match.
// This is robust to models that wrap the value in prose or emit more than one
// (e.g. `["a","b"], ["c"]` — only the first is taken).
func firstJSONValue(s string, open, close byte) string {
	start := strings.IndexByte(s, open)
	if start < 0 {
		return ""
	}
	depth, inStr, esc := 0, false, false
	for i := start; i < len(s); i++ {
		switch c := s[i]; {
		case inStr:
			switch {
			case esc:
				esc = false
			case c == '\\':
				esc = true
			case c == '"':
				inStr = false
			}
		case c == '"':
			inStr = true
		case c == open:
			depth++
		case c == close:
			if depth--; depth == 0 {
				return s[start : i+1]
			}
		}
	}
	return ""
}

// stripScalar reduces a model reply that should have been a single JSON string
// to its bare text: it trims whitespace and surrounding code fences/backticks,
// then unquotes a JSON string ("hi") or drops stray surrounding quotes. Used to
// salvage the bare-scalar reply small models return when only one value was
// requested (see parseCategories, TranslateSegments) instead of a 1-element array.
func stripScalar(s string) string {
	s = strings.TrimSpace(s)
	s = strings.Trim(s, "`")
	s = strings.TrimSpace(s)
	if unq := ""; json.Unmarshal([]byte(s), &unq) == nil {
		return unq
	}
	return strings.Trim(s, `"'`)
}

// stripListMarker removes a single leading bullet ("- ", "* ", "• ") or ordinal
// ("1. ", "1) ") marker from a line, so a reply salvaged from a bulleted/numbered
// list (see SmartReplies) keeps its text without the marker.
func stripListMarker(s string) string {
	s = strings.TrimSpace(s)
	for _, p := range []string{"- ", "* ", "• "} {
		if strings.HasPrefix(s, p) {
			return strings.TrimSpace(s[len(p):])
		}
	}
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i > 0 && i < len(s) && (s[i] == '.' || s[i] == ')') {
		return strings.TrimSpace(s[i+1:])
	}
	return s
}

// SmartReplies suggests up to 3 short, ready-to-send replies to the latest
// message in a thread. It returns plain strings (parsed from a JSON array).
func (a *Assistant) SmartReplies(ctx context.Context, threadContext string) ([]string, error) {
	start := time.Now()
	logging.Trace("ai: smart replies", "op", "SmartReplies", "provider", a.provider().Name(),
		"lang", a.Language(), "context", logging.Body(threadContext))
	system := "You are an email assistant. Suggest 3 short, distinct, ready-to-send replies to the latest " +
		"message in this thread — each a single natural sentence (under about 12 words). " +
		a.languageClause("replies", "thread") +
		"Reply with ONLY a JSON array of exactly 3 strings: no commentary, no code fences."
	ch, err := a.stream(ctx, system, []Msg{{Role: RoleUser, Content: threadContext}})
	if err != nil {
		logging.Trace("ai: smart replies failed", "op", "SmartReplies", "err", err)
		return nil, err
	}
	var b strings.Builder
	for c := range ch {
		if c.Err != nil {
			logging.Trace("ai: smart replies failed", "op", "SmartReplies", "err", c.Err)
			return nil, c.Err
		}
		b.WriteString(c.Text)
	}
	out, err := parseTranslatedSegments(b.String())
	if err != nil {
		// Small models sometimes ignore the JSON-array instruction and answer with
		// a bulleted or newline-separated list. Salvage each non-empty line (marker
		// stripped) as a reply rather than dropping the whole suggestion.
		if salv := salvageReplyLines(b.String()); len(salv) > 0 {
			out, err = salv, nil
		}
	}
	logging.Trace("ai: smart replies done", "op", "SmartReplies",
		"bytes", b.Len(), "results", len(out), "dur", time.Since(start), "err", err)
	return out, err
}

// salvageReplyLines extracts up to 3 reply strings from a non-JSON reply by
// splitting on lines, stripping list markers and quotes, and dropping empties
// and bare JSON punctuation. It returns nothing when the reply looks like an
// attempted (but malformed) JSON array — line-splitting JSON syntax yields
// garbage like `"a",`, and showing no suggestions beats showing garbage.
func salvageReplyLines(raw string) []string {
	t := strings.TrimSpace(raw)
	t = strings.TrimPrefix(t, "```json")
	t = strings.TrimPrefix(t, "```")
	if strings.HasPrefix(strings.TrimSpace(t), "[") {
		return nil
	}
	var out []string
	for _, ln := range strings.Split(raw, "\n") {
		s := stripScalar(stripListMarker(ln))
		switch s {
		case "", "[", "]", ",", "```":
			continue
		}
		out = append(out, s)
		if len(out) == 3 {
			break
		}
	}
	return out
}

// EmailCategories are the fixed action buckets Categorize assigns. A message
// that fits none gets an empty category (no tag), so there is no "Other".
var EmailCategories = []string{
	"Needs reply", "Calendar", "Travel", "Receipt", "Finance", "Security",
	"Discount", "Newsletter", "Notification",
}

// Categorize classifies each email (a short "From / Subject / Snippet" string)
// into exactly one of EmailCategories, returning a category per input in order.
// Inputs and outputs are JSON arrays so many messages classify in one call.
func (a *Assistant) Categorize(ctx context.Context, items []string) ([]string, error) {
	start := time.Now()
	logging.Trace("ai: categorize", "op", "Categorize", "provider", a.provider().Name(), "items", len(items))
	payload, err := json.Marshal(items)
	if err != nil {
		return nil, fmt.Errorf("encode items: %w", err)
	}
	system := "You classify emails into exactly one category each, using these definitions:\n" +
		"- \"Needs reply\": a real person is asking you something or clearly expects a response — " +
		"EXCEPT a meeting/event RSVP, which is always \"Calendar\" instead (see below), even though it also expects a response.\n" +
		"- \"Calendar\": a meeting or event ON THE RECIPIENT'S OWN CALENDAR — invitations, announcements or notices " +
		"(incl. minutes/agendas), reminders, scheduling, or RSVP requests for something the recipient is personally " +
		"invited to or organizing. NOT a marketing email that merely promotes a public webinar/product-launch/conference " +
		"to a broad mailing list, even if it names a date/time — that's \"Newsletter\" or \"Discount\" instead. The test: " +
		"would accepting/attending add a specific personal commitment to the recipient's calendar, or is this just an " +
		"ad for an event anyone on the list could attend? Takes priority over \"Needs reply\" whenever the email is a " +
		"genuine personal meeting/event.\n" +
		"- \"Travel\": flights, hotels, car/train bookings, itineraries, boarding passes.\n" +
		"- \"Receipt\": confirmation of an order/payment ALREADY made — invoices paid, order/shipping/delivery updates.\n" +
		"- \"Finance\": money you still owe or account info — bills or payments DUE, bank/card statements, taxes.\n" +
		"- \"Security\": sign-in alerts, password resets, 2FA/verification codes, account or security changes. " +
		"Takes priority over \"Notification\" whenever the email is about account access or security, even if it " +
		"also reads like a generic automated notice.\n" +
		"- \"Discount\": marketing that contains a usable promo/coupon/discount code or a specific limited-time offer.\n" +
		"- \"Newsletter\": a subscribed publication or content digest for general readers — WITHOUT a specific redeemable " +
		"code. Covers both promotional marketing AND purely editorial content (e.g. a developer/tech/news digest of " +
		"articles and links) even when nothing is being sold — a newsletter doesn't have to be an ad to count. The test " +
		"is WHO the content is about: general-audience publisher content (curated by an editor/company for anyone " +
		"subscribed) is \"Newsletter\"; automated activity about the recipient's OWN account, profile, or connections " +
		"is \"Notification\" instead (see below), even though both can be called a \"digest\".\n" +
		// "suggestions" is spelled out: social networks send connection/job
		// suggestions that are neither alerts nor status updates, and small
		// models read the definition literally (a LinkedIn "add Yuri" email
		// scored "" until suggestions were named). Code-hosting activity is
		// spelled out too: it's the single largest slice of automated mail for
		// a developer inbox, and without an explicit example a model
		// inconsistently drops it to "" instead of Notification.
		"- \"Notification\": automated notices from a service or social network about the recipient's OWN account, " +
		"profile, or connections — alerts, status updates, activity digests, or suggestions (e.g. \"people you may " +
		"know\", job picks, commits pushed, CI results). Always includes code-hosting/dev-tool activity: a pull " +
		"request or issue opened/commented/merged/closed, a code review requested or submitted, a CI/build/deploy run " +
		"result or status change (e.g. GitHub, GitLab, CI bots). Loses to \"Security\" for account/sign-in content and " +
		"to \"Newsletter\" for general publisher content (e.g. a tech newsletter's roundup of articles is \"Newsletter\" " +
		"even though it's also a kind of digest) — this is the catch-all for automated mail that is neither of those.\n" +
		"If none of these clearly applies, use an empty string \"\" for that email. " +
		"The user message is a JSON array of emails, each a short 'From / Subject / Snippet' string. " +
		"Reply with ONLY a JSON array of the same length and order; each element is exactly one of the category " +
		"strings above or \"\". No commentary, no code fences." +
		// The three rules below were added after measuring them against 170
		// labelled emails (bench/, A/B over five prompt variants). On
		// granite-4.1-8b they moved raw accuracy 80.0% -> 88.2% and, weighted by
		// a real inbox mix (~87% Notification), 63.4% -> 81.8%.
		//
		// Output shape: without it a small model answers a one-email request with
		// a bare "[]" instead of [""] or ["Notification"] — 13 of 170 emails,
		// concentrated in the obvious ones (a dev newsletter, a firmware notice, a
		// resignation letter), each stored as no tag. With it: 0.
		" OUTPUT SHAPE, follow exactly: your reply is a JSON array with exactly as many elements as the input " +
		"array -- never fewer. An empty array [] is NEVER a valid reply. When no category applies to an email, " +
		"that email's element is the empty string \"\", so one email with no category is [\"\"] and never []. For one " +
		"email the reply is one element, e.g. [\"Notification\"] or [\"\"]." +
		// Notification precedence: the definition above says Notification loses to
		// Security and Newsletter but never that it BEATS Receipt/Finance/Calendar/
		// Needs reply, so automated mail leaked into those ("installation
		// finished" -> Receipt, "spend alert" -> Finance, "X requested time off" ->
		// Needs reply). Notification is ~87% of a real inbox, so its recall is the
		// only one that moves experienced quality: 60.0% -> 80.0%.
		" Precedence for automated mail: a message generated by a service about the recipient's own account, " +
		"servers, projects, files or usage is \"Notification\" even when it reports a COMPLETED action (an install, " +
		"a backup, a power cycle, a firmware update -- these are NOT \"Receipt\", which requires a purchase, " +
		"payment or physical delivery), even when it mentions spend, quota or usage (NOT \"Finance\", which " +
		"requires money owed or an account balance), even when its subject contains a word like meeting or sync, " +
		"and even when it names a person who did something (NOT \"Needs reply\" -- no human is waiting on an answer " +
		"from the recipient)." +
		// Acknowledgements: needed to counterbalance the rule above. Alone, the
		// precedence rule pushes the model to tag everything and no-tag recall
		// collapses to 0%; alone, this rule fixes no-tag but does nothing for
		// Notification. Together: Notification 80.0% AND no-tag 41.7%, with the
		// best "Needs reply" precision of any variant tried (77.8%).
		" \"Needs reply\" requires an OPEN question or request still waiting on the recipient. It is NOT a thank-you " +
		"or acknowledgement (\"Thanks!\", \"Received\", \"Much appreciated\"), NOT a closing pleasantry that ends a " +
		"thread, NOT a congratulation, NOT an informational FYI the sender says needs no action, and NOT a " +
		"message the recipient sent themselves. Those get \"\"."
	// Temperature 0: classification wants the model's argmax answer. Small
	// local models sampled at the server default flip between the right
	// category and "" for the same email run-to-run.
	zero := 0.0
	// Thinking stays off here (the Options default): classification is an argmax,
	// not a deliberation, and a thinking model is not merely slow — below a large
	// token budget it answers with nothing at all, so the inbox silently stops
	// being tagged.
	ch, err := a.stream(ctx, system, []Msg{{Role: RoleUser, Content: string(payload)}},
		Options{Temperature: &zero})
	if err != nil {
		logging.Trace("ai: categorize failed", "op", "Categorize", "err", err)
		return nil, err
	}
	var b strings.Builder
	for c := range ch {
		if c.Err != nil {
			logging.Trace("ai: categorize failed", "op", "Categorize", "err", c.Err)
			return nil, c.Err
		}
		b.WriteString(c.Text)
	}
	if strings.TrimSpace(b.String()) == "" {
		// A reasoning model whose endpoint ignored the thinking-off knobs spends its
		// whole budget in the reasoning channel and returns empty content. Say so,
		// because the symptom otherwise reads as "AI is broken" rather than
		// "this model needs thinking turned off".
		err := fmt.Errorf("model %s returned no content: if it is a reasoning model, "+
			"this endpoint may not honour reasoning_effort/enable_thinking", a.ActiveModel())
		logging.Trace("ai: categorize empty reply", "op", "Categorize", "err", err)
		return nil, err
	}
	out, err := parseCategories(b.String(), len(items))
	logging.Trace("ai: categorize done", "op", "Categorize",
		"bytes", b.Len(), "reply", logging.Body(b.String()),
		"results", len(out), "dur", time.Since(start), "err", err)
	return out, err
}

// parseCategories reads the model's categorize reply into n canonical category
// strings. The normal reply is a JSON array (parseTranslatedSegments); small
// models also produce a nested array (`[["Notification"]]`) or, for a single
// email, a bare scalar (`""` or `Notification`). Every element is mapped onto
// the canonical category set via MatchCategory, so near-misses ("Notifications",
// "category: Notification") still tag rather than silently dropping to "".
func parseCategories(raw string, n int) ([]string, error) {
	out, err := parseTranslatedSegments(raw)
	if err != nil {
		// Over-bracketed reply: a nested array of one-element arrays.
		var nested [][]string
		if arr := firstJSONArray(raw); arr != "" && json.Unmarshal([]byte(arr), &nested) == nil {
			out = make([]string, len(nested))
			for i, inner := range nested {
				if len(inner) > 0 {
					out[i] = inner[0]
				}
			}
			err = nil
		}
	}
	if err != nil {
		// Truncated reply: the model emitted EOS mid-array, so the closing "]"
		// never arrived and no balanced array exists. Salvage the complete
		// prefix — the caller stores those and leaves the rest for a later pass.
		if prefix := truncatedStringArray(raw); len(prefix) > 0 {
			out, err = prefix, nil
		}
	}
	if err == nil {
		if len(out) == 0 && n == 1 {
			// A clean, complete "[]" reply to a single-item request is some
			// models' way of saying "none of the categories apply" rather than
			// the expected `[""]` — a real parse success, not a short/malformed
			// reply. Treat it as a legitimate "no category" result instead of
			// surfacing it to the caller as an error (which would wrongly flag
			// a perfectly healthy provider as failing).
			return []string{""}, nil
		}
		for i := range out {
			out[i] = MatchCategory(out[i])
		}
		return out, nil
	}
	if n != 1 {
		return nil, err
	}
	// Tolerate a JSON-quoted string ("Notification") or a bare word.
	return []string{MatchCategory(stripScalar(raw))}, nil
}

// truncatedStringArray reads the longest complete prefix of string elements
// from a JSON array whose closing bracket never arrived. Nil when raw doesn't
// start an array of strings.
func truncatedStringArray(raw string) []string {
	start := strings.IndexByte(raw, '[')
	if start < 0 {
		return nil
	}
	dec := json.NewDecoder(strings.NewReader(raw[start:]))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('[') {
		return nil
	}
	var out []string
	for {
		tok, err := dec.Token()
		if err != nil {
			return out // truncation point (or clean "]" — but then parsing above succeeded)
		}
		s, ok := tok.(string)
		if !ok {
			return out
		}
		out = append(out, s)
	}
}

// MatchCategory maps a model-produced category string onto the canonical
// EmailCategories entry, tolerating the near-misses small models emit: case
// differences, surrounding quotes/punctuation, a plural ("Notifications"), or
// the category embedded in a short phrase ("Category: Needs reply"). Returns
// "" (no tag) when nothing matches unambiguously.
func MatchCategory(s string) string {
	s = strings.TrimSpace(strings.Trim(strings.TrimSpace(s), "\"'`.,:;!"))
	if s == "" {
		return ""
	}
	for _, c := range EmailCategories {
		if strings.EqualFold(s, c) {
			return c
		}
	}
	found := ""
	ls := strings.ToLower(s)
	for _, c := range EmailCategories {
		if strings.Contains(ls, strings.ToLower(c)) {
			if found != "" {
				return "" // two categories named — ambiguous, better no tag
			}
			found = c
		}
	}
	if found != "" {
		return found
	}
	// Off-list labels small models actually emit (seen in traces), mapped onto
	// the canonical bucket they mean. Exact-fold matches only — no containment,
	// so a longer hallucination doesn't get creatively reinterpreted.
	aliases := map[string]string{
		"marketing":  "Newsletter",
		"promotion":  "Newsletter",
		"promotions": "Newsletter",
		"promo":      "Newsletter",
		"invitation": "Calendar",
		"invite":     "Calendar",
		"meeting":    "Calendar",
		"alert":      "Notification",
		"alerts":     "Notification",
	}
	return aliases[ls]
}

// Proofread streams a grammar- and spelling-corrected version of the user's
// email text, preserving meaning, language, line breaks, quoted lines (starting
// with '>'), and any signature.
func (a *Assistant) Proofread(ctx context.Context, text string) (<-chan Chunk, error) {
	logging.Trace("ai: proofread", "op", "Proofread", "provider", a.provider().Name(),
		"bytes", len(text), "text", logging.Body(text))
	system := "You are a proofreader for email. Correct only spelling, grammar, and punctuation in the user's " +
		"text. Preserve the meaning, tone, language, line breaks, any quoted lines (those starting with '>'), " +
		"and any signature, exactly. Return only the corrected text — no commentary, no surrounding quotes, no " +
		"code fences."
	return a.stream(ctx, system, []Msg{{Role: RoleUser, Content: text}})
}

// Refine streams the user's email text rewritten per their instruction ("make
// it shorter", "more formal", …), preserving the language and any quoted lines
// or signature unless the instruction says otherwise.
func (a *Assistant) Refine(ctx context.Context, text, instruction string) (<-chan Chunk, error) {
	logging.Trace("ai: refine", "op", "Refine", "provider", a.provider().Name(),
		"bytes", len(text), "instruction", instruction, "text", logging.Body(text))
	system := "You revise email text the user is writing. Rewrite the user's text following their instruction. " +
		"Keep the original language and meaning except where the instruction asks otherwise; preserve line " +
		"breaks, any quoted lines (those starting with '>'), and any signature unless told to change them. " +
		"Return only the revised text — no commentary, no surrounding quotes, no code fences."
	prompt := "Instruction: " + instruction + "\n\nText:\n" + text
	return a.stream(ctx, system, []Msg{{Role: RoleUser, Content: prompt}})
}

// AnalyzeEmail streams a phishing/scam risk assessment of an email. emailContext
// is the sender, subject, body, and any automated signals (auth result,
// heuristic warnings). The reply leads with a one-line verdict, then reasons.
func (a *Assistant) AnalyzeEmail(ctx context.Context, emailContext string) (<-chan Chunk, error) {
	logging.Trace("ai: analyze email", "op", "AnalyzeEmail", "provider", a.provider().Name(),
		"lang", a.Language(), "bytes", len(emailContext), "context", logging.Body(emailContext))
	// The verdict line is prose the user reads, not a token anything parses, so
	// off English it is written in the chosen language like the reasons under it.
	// Naming the three judgements as English literals does not survive that: the
	// model copies them, and a Russian analysis came back headed by an English
	// "Verdict: Looks legitimate" above four Russian reasons (measured, twice —
	// adding "translated in full" to the literals changed nothing). So off
	// English the literals are gone and the judgements are described as meanings.
	verdict := "Reply with a first line that is exactly one of: 'Verdict: Looks legitimate', " +
		"'Verdict: Be cautious', or 'Verdict: Likely phishing'"
	if a.Language() != DefaultLanguage {
		verdict = "Reply with a first line holding only the verdict, " + a.languagePhrase("email") +
			": the word for 'verdict', a colon, and one of exactly three judgements — that the email " +
			"looks legitimate, that the reader should be cautious, or that it is likely phishing"
	}
	system := "You are a security assistant helping a user judge whether an email is a phishing, scam, or " +
		"social-engineering attempt. Weigh signals like a false sense of urgency or threats, requests for " +
		"passwords, payment, or personal information, mismatched or lookalike sender addresses, suspicious or " +
		"mismatched links, and unusual requests. You are given the email plus any automated authentication " +
		"result and warnings. " + verdict + ". Then give 2-4 short bullet points (each " +
		"starting with '- ') explaining why. Be concise and factual; do not invent details. " +
		a.languageClause("verdict and reasons", "email")
	return a.stream(ctx, system, []Msg{{Role: RoleUser, Content: emailContext}})
}

// Ping issues a tiny request to verify the provider, endpoint, and key actually
// work. It returns the first error from the stream, or nil on success.
func (a *Assistant) Ping(ctx context.Context) error {
	start := time.Now()
	logging.Trace("ai: ping", "op", "Ping", "provider", a.provider().Name())
	ch, err := a.stream(ctx, "Reply with the single word OK.", []Msg{{Role: RoleUser, Content: "ping"}})
	if err != nil {
		logging.Trace("ai: ping failed", "op", "Ping", "dur", time.Since(start), "err", err)
		return err
	}
	for c := range ch {
		if c.Err != nil {
			logging.Trace("ai: ping failed", "op", "Ping", "dur", time.Since(start), "err", c.Err)
			return c.Err
		}
	}
	logging.Trace("ai: ping done", "op", "Ping", "dur", time.Since(start), "status", "ok")
	return nil
}

// SummarizeThread streams a short bullet-point summary of an email thread, for
// someone catching up quickly. threadContext is the thread rendered as plain
// text (oldest message first). The reply is plain text — a few "- " bullets.
func (a *Assistant) SummarizeThread(ctx context.Context, threadContext string) (<-chan Chunk, error) {
	logging.Trace("ai: summarize thread", "op", "SummarizeThread", "provider", a.provider().Name(),
		"lang", a.Language(), "bytes", len(threadContext), "context", logging.Body(threadContext))
	system := "You are an email assistant. Summarize the following email thread for someone catching up " +
		"quickly. Reply with 2-5 short bullet points, one per line, each starting with '- ', covering the key " +
		"points, decisions, and any open questions or action items awaiting a response. Be concise and " +
		"factual. " + a.languageClause("summary", "thread") + "Output " +
		"only the bullet points — no heading, no preamble such as 'Here is', and no code fences."
	user := "Email thread to summarize:\n\n" + threadContext
	return a.stream(ctx, system, []Msg{{Role: RoleUser, Content: user}})
}

// DraftNew streams a brand-new email body from an instruction (what the user
// wants to say); subject is an optional hint. There is no thread to reply to,
// so this is used when composing from scratch.
func (a *Assistant) DraftNew(ctx context.Context, subject, instruction string, omitSignature bool) (<-chan Chunk, error) {
	system := "You are an email assistant. Write a clear, concise, professional email body from the user's " +
		"instruction. Output only the body — no subject line and no preamble such as 'Here is'. Match the " +
		"language of the instruction."
	if omitSignature {
		system += " Do not add a closing sign-off or signature — one is appended automatically."
	}
	user := strings.TrimSpace(instruction)
	if user == "" {
		user = "Write a brief, friendly email."
	}
	if s := strings.TrimSpace(subject); s != "" {
		user = "The email subject is: " + s + "\n\n" + user
	}
	logging.Trace("ai: draft new", "op", "DraftNew", "provider", a.provider().Name(),
		"omitSignature", omitSignature, "subject", subject, "prompt", logging.Body(user))
	return a.stream(ctx, system, []Msg{{Role: RoleUser, Content: user}})
}

// GenerateSubject returns a concise subject line for the given email body. The
// model is told to reply with only the subject; cleanSubject defends against a
// stray "Subject:" prefix, surrounding quotes, or extra lines.
func (a *Assistant) GenerateSubject(ctx context.Context, body string) (string, error) {
	start := time.Now()
	logging.Trace("ai: generate subject", "op", "GenerateSubject", "provider", a.provider().Name(),
		"bytes", len(body), "body", logging.Body(body))
	system := "You write a concise, specific email subject line for the email body the user provides. " +
		"Reply with ONLY the subject line: a short noun phrase (ideally under 8 words), in the body's " +
		"language, with no surrounding quotes, no 'Subject:' prefix, and no commentary."
	ch, err := a.stream(ctx, system, []Msg{{Role: RoleUser, Content: body}})
	if err != nil {
		logging.Trace("ai: generate subject failed", "op", "GenerateSubject", "err", err)
		return "", err
	}
	var b strings.Builder
	for c := range ch {
		if c.Err != nil {
			logging.Trace("ai: generate subject failed", "op", "GenerateSubject", "err", c.Err)
			return "", c.Err
		}
		b.WriteString(c.Text)
	}
	subject := cleanSubject(b.String())
	logging.Trace("ai: generate subject done", "op", "GenerateSubject",
		"subject", subject, "dur", time.Since(start))
	return subject, nil
}

// cleanSubject reduces a model reply to a single bare subject line.
func cleanSubject(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	s = strings.TrimSpace(s)
	if strings.HasPrefix(strings.ToLower(s), "subject:") {
		s = strings.TrimSpace(s[len("subject:"):])
	}
	return strings.TrimSpace(strings.Trim(s, `"'`))
}

// DraftReply streams a reply drafted from the thread context. instruction is an
// optional steer (e.g. "decline politely"); empty for a neutral reply. The
// reply is in the AI language (see SetLanguage) unless the instruction names
// another. The instruction's own language does not count: the presets are in
// English, so under LanguageMatch a Dutch email must still get a Dutch reply.
// The language rule (replyLanguageRule) comes last in the user turn, after the
// instruction: local-qwen answered a Dutch email in English in 5 of 12 drafts
// when the rule sat in the system prompt.
func (a *Assistant) DraftReply(ctx context.Context, threadContext, instruction string, omitSignature bool) (<-chan Chunk, error) {
	system := "You are an email assistant. Draft a concise, professional reply to the email thread. " +
		"Output only the reply body — no subject line and no preamble such as 'Here is'."
	if omitSignature {
		system += " Do not add a closing sign-off or signature (e.g. \"Best regards, <name>\") — one is appended automatically."
	}
	user := "Email thread to reply to:\n\n" + threadContext
	if instruction != "" {
		user += "\n\nAdditional instruction: " + instruction
	}
	user += "\n\nLanguage: " + a.replyLanguageRule()
	logging.Trace("ai: draft reply", "op", "DraftReply", "provider", a.provider().Name(),
		"lang", a.Language(), "omitSignature", omitSignature, "instruction", instruction, "prompt", logging.Body(user))
	return a.stream(ctx, system, []Msg{{Role: RoleUser, Content: user}})
}

// replyLanguageRule is DraftReply's language sentence. Each mode has the
// wording that held on local-qwen against a Dutch email with an English preset:
//   - a fixed language leads with the exception, because a closing "Always
//     write the reply in English" overrode "Politely decline, in Dutch." in 3
//     of 3 drafts; led by the exception, 11 of 12 were Dutch and 16 of 16
//     plain declines English;
//   - LanguageMatch leads with the thread, because opening with "if the
//     instruction names a language" made 3 of 16 replies English, the language
//     the preset is written in; led by the thread, 16 of 16 were Dutch.
func (a *Assistant) replyLanguageRule() string {
	const ownLanguage = "The language the instruction itself is written in does not count."
	if a.Language() == LanguageMatch {
		return a.languageClause("reply", "email thread") +
			"Use another language only if the instruction asks for one. " + ownLanguage
	}
	return "If the instruction names a language for the reply, write the reply in that language. " +
		"Otherwise: " + a.languageClause("reply", "email thread") + ownLanguage
}

// SnoozeSuggestion is one AI-proposed wake time with its rationale.
type SnoozeSuggestion struct {
	At     time.Time
	Reason string
}

// SuggestSnooze proposes when a snoozed email should return, based on what the
// email says. An email with a concrete event time yields several useful
// moments (an hour before AND the day before); a deadline yields the day
// before. now anchors "today" for the model and validation. An empty slice
// with nil error means the email suggests nothing usable.
func (a *Assistant) SuggestSnooze(ctx context.Context, now time.Time, emailContext string) ([]SnoozeSuggestion, error) {
	start := time.Now()
	logging.Trace("ai: suggest snooze", "op", "SuggestSnooze", "provider", a.provider().Name(),
		"lang", a.Language(), "bytes", len(emailContext))
	system := "The user snoozes an email to deal with it at the right moment. Today is " +
		now.Format("Monday, 2 January 2006, 15:04") + " (local time). " +
		"If the email implies good times to resurface it, reply with one to three lines, most useful " +
		"first, each EXACTLY in the form YYYY-MM-DD HH:MM|reason (reason under 8 words, " +
		a.languagePhrase("email") + "). For an event or meeting with a known time, offer BOTH one hour before AND the day " +
		"before at 09:00. For a deadline, the day before at 09:00. For a delivery or travel date, that " +
		"morning. Every time must be in the future. If the email suggests no particular time, reply " +
		"exactly: none"
	ch, err := a.stream(ctx, system, []Msg{{Role: RoleUser, Content: emailContext}})
	if err != nil {
		logging.Trace("ai: suggest snooze failed", "op", "SuggestSnooze", "err", err)
		return nil, err
	}
	var b strings.Builder
	for c := range ch {
		if c.Err != nil {
			logging.Trace("ai: suggest snooze failed", "op", "SuggestSnooze", "err", c.Err)
			return nil, c.Err
		}
		b.WriteString(c.Text)
	}
	suggestions := parseSnoozeSuggestions(b.String(), now)
	logging.Trace("ai: suggest snooze done", "op", "SuggestSnooze", "count", len(suggestions),
		"raw", logging.Body(b.String()), "dur", time.Since(start))
	return suggestions, nil
}

// parseSnoozeSuggestions parses up to three "YYYY-MM-DD HH:MM|reason" lines in
// local time. Malformed, past, or duplicate lines are skipped — the caller
// just offers fewer suggestions, never an error the user has to see.
func parseSnoozeSuggestions(s string, now time.Time) []SnoozeSuggestion {
	var out []SnoozeSuggestion
	seen := map[int64]bool{}
	for _, line := range strings.Split(s, "\n") {
		stamp, reason, _ := strings.Cut(strings.TrimSpace(line), "|")
		t, err := time.ParseInLocation("2006-01-02 15:04", strings.TrimSpace(stamp), now.Location())
		if err != nil || !t.After(now) || seen[t.Unix()] {
			continue
		}
		seen[t.Unix()] = true
		out = append(out, SnoozeSuggestion{At: t, Reason: strings.TrimSpace(reason)})
		if len(out) == 3 {
			break
		}
	}
	return out
}

// BriefSummary condenses an email into one very short line for a desktop
// notification. Hard-capped client-side so a rambling model can't blow up the
// notification bubble.
func (a *Assistant) BriefSummary(ctx context.Context, emailContext string) (string, error) {
	start := time.Now()
	logging.Trace("ai: brief summary", "op", "BriefSummary", "provider", a.provider().Name(),
		"lang", a.Language(), "bytes", len(emailContext))
	system := "Summarize this email in ONE very short sentence, at most 12 words. " +
		a.languageClause("summary", "email") +
		"State the gist (what they want / what happened), not that it is an email. " +
		"Reply with only that sentence — no preamble, no quotes."
	ch, err := a.stream(ctx, system, []Msg{{Role: RoleUser, Content: emailContext}})
	if err != nil {
		logging.Trace("ai: brief summary failed", "op", "BriefSummary", "err", err)
		return "", err
	}
	var b strings.Builder
	for c := range ch {
		if c.Err != nil {
			logging.Trace("ai: brief summary failed", "op", "BriefSummary", "err", c.Err)
			return "", c.Err
		}
		b.WriteString(c.Text)
	}
	gist := strings.Join(strings.Fields(b.String()), " ") // collapse newlines/runs
	gist = strings.Trim(gist, `"'`)
	if r := []rune(gist); len(r) > 140 {
		gist = string(r[:139]) + "…"
	}
	logging.Trace("ai: brief summary done", "op", "BriefSummary", "gist", gist, "dur", time.Since(start))
	return gist, nil
}
