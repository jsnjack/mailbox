package ai

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakeProvider records the prompt it was given and replays canned chunks.
type fakeProvider struct {
	gotSystem string
	gotMsgs   []Msg
	chunks    []Chunk
}

func (f *fakeProvider) Name() string { return "fake" }
func (f *fakeProvider) Stream(_ context.Context, system string, msgs []Msg) (<-chan Chunk, error) {
	f.gotSystem, f.gotMsgs = system, msgs
	ch := make(chan Chunk, len(f.chunks))
	for _, c := range f.chunks {
		ch <- c
	}
	close(ch)
	return ch, nil
}

func TestSummarizeThread(t *testing.T) {
	fp := &fakeProvider{chunks: []Chunk{{Text: "- A asked B\n"}, {Text: "- B agreed"}}}
	a := NewAssistant(fp)
	ch, err := a.SummarizeThread(context.Background(), "From: A\nSubject: Hi\n\nPlease confirm.")
	if err != nil {
		t.Fatalf("SummarizeThread: %v", err)
	}
	var b strings.Builder
	for c := range ch {
		if c.Err != nil {
			t.Fatalf("chunk err: %v", c.Err)
		}
		b.WriteString(c.Text)
	}
	if got := b.String(); got != "- A asked B\n- B agreed" {
		t.Fatalf("summary = %q", got)
	}
	// The thread text must reach the model as the user turn; the system prompt
	// must instruct a bullet summary.
	if len(fp.gotMsgs) != 1 || !strings.Contains(fp.gotMsgs[0].Content, "Please confirm.") {
		t.Fatalf("thread context not passed as user message: %+v", fp.gotMsgs)
	}
	if !strings.Contains(fp.gotSystem, "bullet") {
		t.Fatalf("system prompt missing bullet instruction: %q", fp.gotSystem)
	}
	// Summaries must always be produced in English.
	if !strings.Contains(fp.gotSystem, "English") {
		t.Fatalf("system prompt should force English: %q", fp.gotSystem)
	}
}

func TestSmartReplies(t *testing.T) {
	fp := &fakeProvider{chunks: []Chunk{{Text: `["Sounds good!", `}, {Text: `"Can we reschedule?", "I'll take a look."]`}}}
	got, err := NewAssistant(fp).SmartReplies(context.Background(), "From: a@x.com\nSubject: lunch?\n\nLunch tomorrow?")
	if err != nil {
		t.Fatalf("SmartReplies: %v", err)
	}
	if len(got) != 3 || got[0] != "Sounds good!" || got[2] != "I'll take a look." {
		t.Fatalf("replies = %#v", got)
	}
	if !strings.Contains(fp.gotMsgs[0].Content, "Lunch tomorrow?") {
		t.Fatalf("thread context not passed: %+v", fp.gotMsgs)
	}
}

func TestCategorize(t *testing.T) {
	fp := &fakeProvider{chunks: []Chunk{{Text: `["Needs reply", "Receipt", `}, {Text: `"Newsletter"]`}}}
	got, err := NewAssistant(fp).Categorize(context.Background(), []string{"a", "b", "c"})
	if err != nil {
		t.Fatalf("Categorize: %v", err)
	}
	if len(got) != 3 || got[0] != "Needs reply" || got[2] != "Newsletter" {
		t.Fatalf("categories = %#v", got)
	}
	if !strings.Contains(fp.gotSystem, "Needs reply") {
		t.Fatalf("system prompt missing categories: %q", fp.gotSystem)
	}
}

func TestCategorizeSingleSalvage(t *testing.T) {
	// Small models often answer a single-item classify with a bare scalar
	// instead of a one-element JSON array; parseCategories salvages it.
	cases := []struct {
		reply string
		want  string
	}{
		{`""`, ""},                       // JSON empty string → no tag
		{`[]`, ""},                       // clean empty array (some models' "no match" for one item) → no tag
		{`Notification`, "Notification"}, // bare word
		{"`Needs reply`", "Needs reply"}, // code-fenced
		{`"Receipt"`, "Receipt"},         // quoted scalar
		{`something else`, ""},           // unknown → no tag
		// Real replies from Ministral-3B at temperature 0: a nested array, and
		// near-misses the canonical set must still absorb.
		{"[[\"Notification\"]]", "Notification"},
		{`["Notifications"]`, "Notification"},
		{`Category: Needs reply`, "Needs reply"},
		{`Newsletter or Notification`, ""}, // ambiguous → no tag
		// Off-list labels models emit (seen live) map to their canonical bucket.
		{`["Marketing"]`, "Newsletter"},
		{`Invitation`, "Calendar"},
	}
	for _, tc := range cases {
		fp := &fakeProvider{chunks: []Chunk{{Text: tc.reply}}}
		got, err := NewAssistant(fp).Categorize(context.Background(), []string{"a"})
		if err != nil {
			t.Fatalf("Categorize(%q): %v", tc.reply, err)
		}
		if len(got) != 1 || got[0] != tc.want {
			t.Fatalf("Categorize(%q) = %#v, want [%q]", tc.reply, got, tc.want)
		}
	}
}

// Categorize pins temperature 0 — sampled classification flips between the
// right category and "" run-to-run on small models.
func TestCategorizeTemperatureZero(t *testing.T) {
	sp := &scriptedProvider{chunks: []Chunk{{Text: `["Receipt"]`}}}
	if _, err := NewAssistant(sp).Categorize(context.Background(), []string{"a"}); err != nil {
		t.Fatalf("Categorize: %v", err)
	}
	if sp.gotOpts == nil || sp.gotOpts.Temperature == nil || *sp.gotOpts.Temperature != 0 {
		t.Fatalf("temperature not pinned to 0: %+v", sp.gotOpts)
	}
}

// A truncated batch reply (the model emitted EOS mid-array — seen from
// Ministral-3B on 20-item batches) salvages the answered prefix instead of
// failing the whole batch; the unanswered tail is left for the next pass.
func TestCategorizeTruncatedBatch(t *testing.T) {
	fp := &fakeProvider{chunks: []Chunk{{Text: "[\n\"Calendar\",\n\"\",\n\"Notifications\",\n\""}}}
	got, err := NewAssistant(fp).Categorize(context.Background(), make([]string, 20))
	if err != nil {
		t.Fatalf("Categorize: %v", err)
	}
	// Three complete elements; the fourth was cut mid-string and is dropped.
	if len(got) != 3 || got[0] != "Calendar" || got[1] != "" || got[2] != "Notification" {
		t.Fatalf("salvaged prefix = %#v", got)
	}
}

// A multi-item nested reply maps element-wise.
func TestCategorizeNestedMulti(t *testing.T) {
	fp := &fakeProvider{chunks: []Chunk{{Text: `[["Receipt"],[""],["Notifications"]]`}}}
	got, err := NewAssistant(fp).Categorize(context.Background(), []string{"a", "b", "c"})
	if err != nil {
		t.Fatalf("Categorize: %v", err)
	}
	if len(got) != 3 || got[0] != "Receipt" || got[1] != "" || got[2] != "Notification" {
		t.Fatalf("categories = %#v", got)
	}
}

func TestSmartRepliesSalvage(t *testing.T) {
	// Model ignored the JSON-array instruction and returned a bulleted list.
	fp := &fakeProvider{chunks: []Chunk{{Text: "- Sounds good!\n"}, {Text: "2. Can we reschedule?\n* I'll take a look.\n"}}}
	got, err := NewAssistant(fp).SmartReplies(context.Background(), "ctx")
	if err != nil {
		t.Fatalf("SmartReplies: %v", err)
	}
	want := []string{"Sounds good!", "Can we reschedule?", "I'll take a look."}
	if len(got) != 3 || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("replies = %#v, want %#v", got, want)
	}
}

func TestSmartRepliesMalformedArrayNoGarbage(t *testing.T) {
	// A malformed JSON array (trailing comma) fails to parse; line-splitting its
	// syntax would yield garbage, so we surface the error instead of bad replies.
	fp := &fakeProvider{chunks: []Chunk{{Text: "[\n  \"Sounds good\",\n  \"On my way\",\n]"}}}
	got, err := NewAssistant(fp).SmartReplies(context.Background(), "ctx")
	if err == nil {
		t.Fatalf("expected error for malformed array, got replies %#v", got)
	}
}

func TestTranslateSegmentsSingleSalvage(t *testing.T) {
	// A single segment often comes back as a bare string, not a 1-element array.
	fp := &fakeProvider{chunks: []Chunk{{Text: `"Hola"`}}}
	got, err := NewAssistant(fp).TranslateSegments(context.Background(), []string{"Hello"}, "Spanish")
	if err != nil {
		t.Fatalf("TranslateSegments: %v", err)
	}
	if len(got) != 1 || got[0] != "Hola" {
		t.Fatalf("segments = %#v, want [\"Hola\"]", got)
	}
	// A multi-segment reply that isn't an array must still error (no positional
	// salvage possible), so the caller keeps the originals.
	fp2 := &fakeProvider{chunks: []Chunk{{Text: "Hola"}}}
	if _, err := NewAssistant(fp2).TranslateSegments(context.Background(), []string{"a", "b"}, "Spanish"); err == nil {
		t.Fatal("multi-segment non-array reply should error")
	}
}

func TestProofread(t *testing.T) {
	fp := &fakeProvider{chunks: []Chunk{{Text: "Hi there,\n"}, {Text: "Thanks for your help."}}}
	ch, err := NewAssistant(fp).Proofread(context.Background(), "hi their, thanks for you're help")
	if err != nil {
		t.Fatalf("Proofread: %v", err)
	}
	var b strings.Builder
	for c := range ch {
		b.WriteString(c.Text)
	}
	if b.String() != "Hi there,\nThanks for your help." {
		t.Fatalf("got %q", b.String())
	}
	if !strings.Contains(fp.gotMsgs[0].Content, "you're help") || !strings.Contains(fp.gotSystem, "grammar") {
		t.Fatalf("text/system not passed: %+v / %q", fp.gotMsgs, fp.gotSystem)
	}
}

func TestRefine(t *testing.T) {
	fp := &fakeProvider{chunks: []Chunk{{Text: "Dear team,\n"}, {Text: "Please review the report."}}}
	ch, err := NewAssistant(fp).Refine(context.Background(), "hey all, look at the report", "more formal")
	if err != nil {
		t.Fatalf("Refine: %v", err)
	}
	var b strings.Builder
	for c := range ch {
		b.WriteString(c.Text)
	}
	if b.String() != "Dear team,\nPlease review the report." {
		t.Fatalf("got %q", b.String())
	}
	if !strings.Contains(fp.gotMsgs[0].Content, "more formal") || !strings.Contains(fp.gotMsgs[0].Content, "look at the report") {
		t.Fatalf("instruction/text not passed: %+v", fp.gotMsgs)
	}
	if !strings.Contains(fp.gotSystem, "instruction") {
		t.Fatalf("system prompt wrong: %q", fp.gotSystem)
	}
}

func TestAnalyzeEmail(t *testing.T) {
	fp := &fakeProvider{chunks: []Chunk{{Text: "Verdict: Be cautious\n"}, {Text: "- urgent tone"}}}
	a := NewAssistant(fp)
	ch, err := a.AnalyzeEmail(context.Background(), "From: x@evil.example\nSubject: Verify now\n\nClick here")
	if err != nil {
		t.Fatalf("AnalyzeEmail: %v", err)
	}
	for range ch {
	}
	if len(fp.gotMsgs) != 1 || !strings.Contains(fp.gotMsgs[0].Content, "evil.example") {
		t.Fatalf("email context not passed: %+v", fp.gotMsgs)
	}
	if !strings.Contains(fp.gotSystem, "phishing") || !strings.Contains(fp.gotSystem, "Verdict:") {
		t.Fatalf("system prompt missing phishing/verdict instruction: %q", fp.gotSystem)
	}
}

func TestPing(t *testing.T) {
	if err := NewAssistant(&fakeProvider{chunks: []Chunk{{Text: "OK"}}}).Ping(context.Background()); err != nil {
		t.Fatalf("Ping ok: %v", err)
	}
	wantErr := &fakeProvider{chunks: []Chunk{{Err: context.DeadlineExceeded}}}
	if err := NewAssistant(wantErr).Ping(context.Background()); err == nil {
		t.Fatal("Ping should surface a stream error")
	}
}

func TestDraftNew(t *testing.T) {
	fp := &fakeProvider{chunks: []Chunk{{Text: "Hello,\n"}, {Text: "Let's meet Tuesday."}}}
	a := NewAssistant(fp)
	ch, err := a.DraftNew(context.Background(), "Project sync", "Propose a meeting", false)
	if err != nil {
		t.Fatalf("DraftNew: %v", err)
	}
	var b strings.Builder
	for c := range ch {
		b.WriteString(c.Text)
	}
	if got := b.String(); got != "Hello,\nLet's meet Tuesday." {
		t.Fatalf("draft = %q", got)
	}
	// Both the subject hint and the instruction must reach the model.
	if len(fp.gotMsgs) != 1 ||
		!strings.Contains(fp.gotMsgs[0].Content, "Project sync") ||
		!strings.Contains(fp.gotMsgs[0].Content, "Propose a meeting") {
		t.Fatalf("subject/instruction not passed: %+v", fp.gotMsgs)
	}
}

func TestExtractOpenAIDelta(t *testing.T) {
	tests := []struct {
		name     string
		data     string
		wantText string
		wantDone bool
		wantErr  bool
	}{
		{"content", `{"choices":[{"delta":{"content":"hello"}}]}`, "hello", false, false},
		{"finish", `{"choices":[{"delta":{},"finish_reason":"stop"}]}`, "", true, false},
		{"empty choices", `{"choices":[]}`, "", false, false},
		{"garbage", `not json`, "", false, false},
		{"mid-stream error", `{"error":{"message":"server overloaded"}}`, "", false, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			text, done, err := extractOpenAIDelta([]byte(tc.data))
			if text != tc.wantText || done != tc.wantDone || (err != nil) != tc.wantErr {
				t.Fatalf("got (%q,%v,err=%v), want (%q,%v,err=%v)", text, done, err, tc.wantText, tc.wantDone, tc.wantErr)
			}
		})
	}
}

func TestExtractAnthropicDelta(t *testing.T) {
	tests := []struct {
		name     string
		data     string
		wantText string
		wantDone bool
		wantErr  bool
	}{
		{"text delta", `{"type":"content_block_delta","delta":{"type":"text_delta","text":"hi"}}`, "hi", false, false},
		{"stop", `{"type":"message_stop"}`, "", true, false},
		{"ping", `{"type":"ping"}`, "", false, false},
		{"garbage", `not json`, "", false, false},
		{"mid-stream error", `{"type":"error","error":{"message":"overloaded_error"}}`, "", false, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			text, done, err := extractAnthropicDelta([]byte(tc.data))
			if text != tc.wantText || done != tc.wantDone || (err != nil) != tc.wantErr {
				t.Fatalf("got (%q,%v,err=%v), want (%q,%v,err=%v)", text, done, err, tc.wantText, tc.wantDone, tc.wantErr)
			}
		})
	}
}

func TestOpenAIMessagesPrependsSystem(t *testing.T) {
	msgs := openAIMessages("sys", []Msg{{Role: RoleUser, Content: "hi"}})
	if len(msgs) != 2 || msgs[0]["role"] != "system" || msgs[1]["role"] != "user" {
		t.Fatalf("unexpected messages: %v", msgs)
	}
}

func TestAnthropicMessagesDropsSystem(t *testing.T) {
	msgs := anthropicMessages([]Msg{{Role: RoleSystem, Content: "sys"}, {Role: RoleUser, Content: "hi"}})
	if len(msgs) != 1 || msgs[0]["role"] != "user" {
		t.Fatalf("expected system dropped, got %v", msgs)
	}
}

func TestLoadConfigAndOverrides(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(path, []byte("[ai]\nprovider=\"litellm\"\nendpoint=\"http://argus:4000/v1\"\nmodel=\"gpt-4o\"\n"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if !cfg.Configured() || cfg.Provider != "litellm" || cfg.Model != "gpt-4o" {
		t.Fatalf("unexpected cfg: %+v", cfg)
	}

	t.Setenv("MAILBOX_AI_MODEL", "claude-x")
	cfg, err = LoadConfig(path)
	if err != nil {
		t.Fatalf("load with env override: %v", err)
	}
	if cfg.Model != "claude-x" {
		t.Fatalf("env override not applied: %+v", cfg)
	}
}

func TestNewProvider(t *testing.T) {
	for _, p := range []string{"openai", "litellm", "anthropic"} {
		if _, err := NewProvider(Config{Provider: p, Endpoint: "https://x/v1", Model: "m"}, StaticKey("k")); err != nil {
			t.Fatalf("provider %q: %v", p, err)
		}
	}
	if _, err := NewProvider(Config{Provider: "bogus", Endpoint: "https://x/v1", Model: "m"}, StaticKey("k")); err == nil {
		t.Fatal("expected error for unknown provider")
	}
	if _, err := NewProvider(Config{Provider: "openai", Endpoint: "https://x/v1"}, nil); err == nil {
		t.Fatal("expected error for no model")
	}
}

func TestValidateEndpointRequiresSecureRemoteTransport(t *testing.T) {
	for _, endpoint := range []string{"https://models.example/v1", "http://localhost:11434/v1", "http://127.0.0.1:11434/v1", "http://[::1]:11434/v1"} {
		if err := validateEndpoint(endpoint, false); err != nil {
			t.Errorf("validateEndpoint(%q): %v", endpoint, err)
		}
	}
	for _, endpoint := range []string{"http://argus:4000/v1", "ftp://models.example/v1", "models.example/v1", "https://user:secret@models.example/v1"} {
		if err := validateEndpoint(endpoint, false); err == nil {
			t.Errorf("validateEndpoint(%q) unexpectedly succeeded", endpoint)
		}
	}
	if err := validateEndpoint("http://argus:4000/v1", true); err != nil {
		t.Fatalf("explicit insecure opt-in rejected: %v", err)
	}
}

// A chain entry inherits blank provider/endpoint from the top level; each
// entry's key is looked up for its own provider+endpoint.
func TestNewProviderChain(t *testing.T) {
	cfg := Config{
		Provider:          "litellm",
		Endpoint:          "http://argus:4000/v1",
		AllowInsecureHTTP: true,
		Chain: []ModelConfig{
			{Model: "big", AllowInsecureHTTP: true},
			{Model: "granite", Provider: "openai", Endpoint: "http://localhost:11434/v1"},
		},
	}
	var asked [][2]string
	p, err := NewProvider(cfg, func(provider, endpoint string) string {
		asked = append(asked, [2]string{provider, endpoint})
		return ""
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	if _, ok := p.(*failoverProvider); !ok {
		t.Fatalf("want a failover chain, got %T", p)
	}
	want := [][2]string{
		{"litellm", "http://argus:4000/v1"},
		{"openai", "http://localhost:11434/v1"},
	}
	if len(asked) != 2 || asked[0] != want[0] || asked[1] != want[1] {
		t.Fatalf("keyFor calls = %v, want %v", asked, want)
	}

	// A chain entry with an unknown provider fails the whole build.
	cfg.Chain[1].Provider = "bogus"
	if _, err := NewProvider(cfg, nil); err == nil {
		t.Fatal("expected error for unknown chain provider")
	}
}

// ResolvedChain: [[ai.chain]] wins over models, inherits blanks, drops
// model-less entries; the legacy list resolves onto the top-level values.
func TestResolvedChain(t *testing.T) {
	legacy := Config{Provider: "openai", Endpoint: "http://x/v1", Models: []string{"a", "b"}}
	got := legacy.ResolvedChain()
	if len(got) != 2 || got[0] != (ModelConfig{Model: "a", Provider: "openai", Endpoint: "http://x/v1"}) {
		t.Fatalf("legacy chain = %+v", got)
	}

	chained := Config{
		Provider: "litellm", Endpoint: "http://argus:4000/v1", Models: []string{"ignored"},
		Chain: []ModelConfig{{Model: "big"}, {Provider: "openai"}, {Model: "local", Endpoint: "http://l:1/v1"}},
	}
	got = chained.ResolvedChain()
	if len(got) != 2 {
		t.Fatalf("chain = %+v, want the model-less entry dropped", got)
	}
	if got[0] != (ModelConfig{Model: "big", Provider: "litellm", Endpoint: "http://argus:4000/v1"}) {
		t.Fatalf("inherited entry = %+v", got[0])
	}
	if got[1] != (ModelConfig{Model: "local", Provider: "litellm", Endpoint: "http://l:1/v1"}) {
		t.Fatalf("override entry = %+v", got[1])
	}

	if !chained.Configured() {
		t.Fatal("resolved chain should be Configured")
	}
	if (Config{Chain: []ModelConfig{{Model: "m"}}}).Configured() {
		t.Fatal("chain without provider/endpoint anywhere must not be Configured")
	}
}

func TestSaveConfigRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "config.toml") // dir created by SaveConfig
	want := Config{Provider: "anthropic", Endpoint: "https://api.anthropic.com/v1", Model: "claude-sonnet-4-6"}
	if err := SaveConfig(path, want); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	got, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if got.Provider != want.Provider || got.Endpoint != want.Endpoint || got.Model != want.Model || len(got.Models) != 0 {
		t.Fatalf("round-trip mismatch: got %+v, want %+v", got, want)
	}
}

// A multi-model config round-trips, mirrors the primary into the single-model
// field (downgrade compatibility), and resolves the priority list.
func TestSaveConfigModelsRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	in := Config{Provider: "litellm", Endpoint: "http://argus:4000/v1", Models: []string{"big-cloud", "small-local"}}
	if err := SaveConfig(path, in); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	got, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if list := got.ModelList(); len(list) != 2 || list[0] != "big-cloud" || list[1] != "small-local" {
		t.Fatalf("ModelList = %#v", got.ModelList())
	}
	if got.Model != "big-cloud" {
		t.Fatalf("single-model mirror = %q, want primary", got.Model)
	}
	if !got.Configured() {
		t.Fatal("multi-model config should be Configured")
	}

	// The env override pins a single model with no fallbacks.
	t.Setenv("MAILBOX_AI_MODEL", "pinned")
	got, err = LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig with env override: %v", err)
	}
	if list := got.ModelList(); len(list) != 1 || list[0] != "pinned" {
		t.Fatalf("env override ModelList = %#v", list)
	}
}

// A chain with per-entry endpoints round-trips through the file, mirrors the
// primary into the legacy top-level fields (downgrade compatibility), and is
// pinned flat by the MAILBOX_AI_MODEL override.
func TestSaveConfigChainRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	in := Config{
		Provider: "litellm",
		Chain: []ModelConfig{
			{Model: "big", Endpoint: "http://argus:4000/v1", AllowInsecureHTTP: true},
			{Model: "granite", Provider: "openai", Endpoint: "http://localhost:11434/v1"},
		},
	}
	if err := SaveConfig(path, in); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	got, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	chain := got.ResolvedChain()
	if len(chain) != 2 || chain[0].Endpoint != "http://argus:4000/v1" || !chain[0].AllowInsecureHTTP || chain[1].Endpoint != "http://localhost:11434/v1" {
		t.Fatalf("chain round-trip = %+v", chain)
	}
	if got.Model != "big" || got.Endpoint != "http://argus:4000/v1" || !got.AllowInsecureHTTP {
		t.Fatalf("legacy mirror = model %q endpoint %q, want the primary's", got.Model, got.Endpoint)
	}
	if !got.Configured() {
		t.Fatal("chain config should be Configured")
	}

	t.Setenv("MAILBOX_AI_MODEL", "pinned")
	got, err = LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig with env override: %v", err)
	}
	if chain := got.ResolvedChain(); len(chain) != 1 || chain[0].Model != "pinned" {
		t.Fatalf("env pin over chain = %+v", chain)
	}
}

// A chain whose entries all sit on the top-level provider/endpoint is saved as
// the plain models list, not [[ai.chain]] blocks.
func TestSaveConfigChainCollapsesWhenUniform(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	in := Config{
		Provider: "litellm", Endpoint: "http://argus:4000/v1",
		Chain: []ModelConfig{{Model: "big"}, {Model: "small"}},
	}
	if err := SaveConfig(path, in); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	got, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if len(got.Chain) != 0 {
		t.Fatalf("uniform chain should collapse to models, got %+v", got.Chain)
	}
	if list := got.ModelList(); len(list) != 2 || list[0] != "big" || list[1] != "small" {
		t.Fatalf("ModelList = %#v", list)
	}
}

func TestMissingConfigFileNotAnError(t *testing.T) {
	cfg, err := LoadConfig(filepath.Join(t.TempDir(), "absent.toml"))
	if err != nil {
		t.Fatalf("absent file should not error: %v", err)
	}
	if cfg.Configured() {
		t.Fatal("absent config should not be Configured")
	}
}

func TestParseTranslatedSegments(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want []string
		ok   bool
	}{
		{"plain array", `["Hallo","Welt"]`, []string{"Hallo", "Welt"}, true},
		{"code fence", "```json\n[\"a\",\"b\"]\n```", []string{"a", "b"}, true},
		{"prose around", `Sure! ["x"] done`, []string{"x"}, true},
		{"multiple arrays", `["a","b"], ["c"]`, []string{"a", "b"}, true}, // regression: only the first
		{"bracket inside string", `["a [1]","b"]`, []string{"a [1]", "b"}, true},
		{"no array", `not json`, nil, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := parseTranslatedSegments(c.in)
			if c.ok != (err == nil) {
				t.Fatalf("err=%v, ok=%v", err, c.ok)
			}
			if c.ok && (len(got) != len(c.want) || (len(got) > 0 && got[0] != c.want[0])) {
				t.Fatalf("got %v, want %v", got, c.want)
			}
		})
	}
}

func TestCleanSubject(t *testing.T) {
	cases := []struct{ in, want string }{
		{"Quarterly report ready", "Quarterly report ready"},
		{"Subject: Lunch on Friday", "Lunch on Friday"},
		{"subject:  Trimmed  ", "Trimmed"},
		{"\"Quoted subject\"", "Quoted subject"},
		{"First line\nSecond line", "First line"},
		{"  spaced out  ", "spaced out"},
		{"", ""},
	}
	for _, c := range cases {
		if got := cleanSubject(c.in); got != c.want {
			t.Errorf("cleanSubject(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestTranslateSegmentsKeyed(t *testing.T) {
	// The reply is keyed, so it survives arriving out of order and with a key we
	// never asked for.
	fp := &fakeProvider{chunks: []Chunk{{Text: `{"2":"three","0":"one","1":"two","7":"stray"}`}}}
	got, err := NewAssistant(fp).TranslateSegments(context.Background(), []string{"een", "twee", "drie"}, "English")
	if err != nil {
		t.Fatalf("TranslateSegments: %v", err)
	}
	if want := []string{"one", "two", "three"}; !slices.Equal(got, want) {
		t.Fatalf("segments = %#v, want %#v", got, want)
	}
	// The request names each snippet by index, in numeric order.
	if len(fp.gotMsgs) != 1 || fp.gotMsgs[0].Content != `{"0":"een","1":"twee","2":"drie"}` {
		t.Fatalf("payload = %q", fp.gotMsgs[0].Content)
	}
}

func TestTranslateSegmentsKeyedGapKeepsPosition(t *testing.T) {
	// A snippet the model dropped comes back empty — and, crucially, in its own
	// slot: the translations after it must not shift up onto the wrong text. This
	// is the whole reason the protocol is keyed rather than positional.
	fp := &fakeProvider{chunks: []Chunk{{Text: `{"0":"one","2":"three"}`}}}
	got, err := NewAssistant(fp).TranslateSegments(context.Background(), []string{"een", "twee", "drie"}, "English")
	if err != nil {
		t.Fatalf("TranslateSegments: %v", err)
	}
	if want := []string{"one", "", "three"}; !slices.Equal(got, want) {
		t.Fatalf("segments = %#v, want %#v", got, want)
	}
}

func TestTranslateSegmentsKeyedNumberValue(t *testing.T) {
	// A digits-only snippet can come back as a JSON number; one such value must
	// not throw away the whole reply.
	fp := &fakeProvider{chunks: []Chunk{{Text: `{"0":"one","1":2}`}}}
	got, err := NewAssistant(fp).TranslateSegments(context.Background(), []string{"een", "2"}, "English")
	if err != nil {
		t.Fatalf("TranslateSegments: %v", err)
	}
	if want := []string{"one", "2"}; !slices.Equal(got, want) {
		t.Fatalf("segments = %#v, want %#v", got, want)
	}
}

func TestTranslateSegmentsArrayReplyStillWorks(t *testing.T) {
	// A model that ignores the keyed shape and answers with an array is still
	// usable, positionally, as before.
	fp := &fakeProvider{chunks: []Chunk{{Text: `["one","two"]`}}}
	got, err := NewAssistant(fp).TranslateSegments(context.Background(), []string{"een", "twee"}, "English")
	if err != nil {
		t.Fatalf("TranslateSegments: %v", err)
	}
	if want := []string{"one", "two"}; !slices.Equal(got, want) {
		t.Fatalf("segments = %#v, want %#v", got, want)
	}
}

func TestTranslateSegmentsUnusableReplyErrors(t *testing.T) {
	// An object with none of the keys we asked for is not a translation.
	fp := &fakeProvider{chunks: []Chunk{{Text: `{"note":"I cannot help with that"}`}}}
	if _, err := NewAssistant(fp).TranslateSegments(context.Background(), []string{"een", "twee"}, "English"); err == nil {
		t.Fatal("expected an error for a reply with no indexed translations")
	}
}

// TestLanguage covers the Preferences setting end to end at the prompt level,
// across every op that tells the user something about their mail or drafts a
// reply for them: the default
// forces English regardless of the mail's own language, a chosen language
// replaces it, and LanguageMatch goes back to following the mail. The prompt is
// the only place the setting exists, so this is where it can break.
func TestLanguage(t *testing.T) {
	ops := []struct {
		name string
		call func(*Assistant) error
	}{
		{"SummarizeThread", func(a *Assistant) error {
			_, err := a.SummarizeThread(context.Background(), "From: A\n\nOlá.")
			return err
		}},
		{"BriefSummary", func(a *Assistant) error {
			_, err := a.BriefSummary(context.Background(), "From: A\n\nOlá.")
			return err
		}},
		{"AnalyzeEmail", func(a *Assistant) error {
			_, err := a.AnalyzeEmail(context.Background(), "From: A\n\nOlá.")
			return err
		}},
		{"SmartReplies", func(a *Assistant) error {
			_, err := a.SmartReplies(context.Background(), "From: A\n\nOlá.")
			return err
		}},
	}
	tests := []struct {
		name       string
		lang       string
		want, dont string
	}{
		{name: "default is English", lang: "", want: "in English", dont: "same language"},
		{name: "unset trims to default", lang: "  ", want: "in English", dont: "same language"},
		{name: "chosen language", lang: "Portuguese", want: "in Portuguese", dont: "English"},
		{name: "match follows the mail", lang: LanguageMatch, want: "same language as the", dont: "Always write"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, op := range ops {
				fp := &fakeProvider{chunks: []Chunk{{Text: "ok"}}}
				a := NewAssistant(fp)
				a.SetLanguage(tt.lang)
				if err := op.call(a); err != nil {
					t.Fatalf("%s: %v", op.name, err)
				}
				if !strings.Contains(fp.gotSystem, tt.want) {
					t.Fatalf("%s system prompt missing %q: %q", op.name, tt.want, fp.gotSystem)
				}
				if strings.Contains(fp.gotSystem, tt.dont) {
					t.Fatalf("%s system prompt should not contain %q: %q", op.name, tt.dont, fp.gotSystem)
				}
			}
		})
	}
}

// TestLanguageDraftReply: a drafted reply follows the AI language, but an
// instruction that names a language ("reply in Dutch") wins, and the language
// the instruction happens to be written in does not. The rule closes the user
// turn, after the instruction, where a small model still heeds it.
func TestLanguageDraftReply(t *testing.T) {
	const (
		namedFirst  = "If the instruction names a language for the reply, write the reply in that language. Otherwise: "
		namedAfter  = "Use another language only if the instruction asks for one."
		ownLanguage = "The language the instruction itself is written in does not count."
	)
	for _, tt := range []struct{ lang, want, dont, exception string }{
		{"", "Always write the reply in English", "same language", namedFirst},
		{"Portuguese", "Always write the reply in Portuguese", "English", namedFirst},
		{LanguageMatch, "Write the reply in the same language as the email thread", "Always write", namedAfter},
	} {
		fp := &fakeProvider{chunks: []Chunk{{Text: "ok"}}}
		a := NewAssistant(fp)
		a.SetLanguage(tt.lang)
		if _, err := a.DraftReply(context.Background(), "From: A\n\nHoi.", "Politely decline.", false); err != nil {
			t.Fatal(err)
		}
		user := fp.gotMsgs[0].Content
		_, rule, ok := strings.Cut(user, "Additional instruction: Politely decline.")
		if !ok || !strings.Contains(rule, tt.want) || strings.Contains(rule, tt.dont) {
			t.Errorf("lang %q: the reply language does not follow the instruction as %q: %q", tt.lang, tt.want, user)
		}
		if !strings.Contains(rule, tt.exception) || !strings.Contains(rule, ownLanguage) {
			t.Errorf("lang %q: an instruction cannot name a language, or its own language counts: %q", tt.lang, user)
		}
		if strings.Contains(fp.gotSystem, "language") {
			t.Errorf("lang %q: the system prompt names a language too: %q", tt.lang, fp.gotSystem)
		}
	}
}

// TestLanguageKeepsUserText: the ops that rework text the user wrote keep its
// language, whatever the AI language is.
func TestLanguageKeepsUserText(t *testing.T) {
	ops := map[string]func(a *Assistant) error{
		"Refine": func(a *Assistant) error {
			_, err := a.Refine(context.Background(), "Hoi Ramon", "shorter")
			return err
		},
		"Proofread": func(a *Assistant) error {
			_, err := a.Proofread(context.Background(), "Hoi Ramon")
			return err
		},
		"Subject": func(a *Assistant) error {
			_, err := a.GenerateSubject(context.Background(), "Hoi Ramon")
			return err
		},
		"DraftNew": func(a *Assistant) error {
			_, err := a.DraftNew(context.Background(), "", "zeg hoi", false)
			return err
		},
	}
	for name, op := range ops {
		fp := &fakeProvider{chunks: []Chunk{{Text: "ok"}}}
		a := NewAssistant(fp)
		a.SetLanguage("Portuguese")
		if err := op(a); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if strings.Contains(fp.gotSystem, "Portuguese") {
			t.Errorf("%s follows the AI language instead of the user's text: %q", name, fp.gotSystem)
		}
	}
}

// TestLanguageSnoozeReasons covers the one op whose output format leaves no room
// for a whole sentence: the language rides in the reason's parenthetical, and the
// machine-readable timestamp is untouched.
func TestLanguageSnoozeReasons(t *testing.T) {
	for _, tt := range []struct {
		lang, want string
	}{
		{"", "8 words, in English)"},
		{"Portuguese", "8 words, in Portuguese)"},
		{LanguageMatch, "8 words, in the email's language)"},
	} {
		fp := &fakeProvider{chunks: []Chunk{{Text: "none"}}}
		a := NewAssistant(fp)
		a.SetLanguage(tt.lang)
		if _, err := a.SuggestSnooze(context.Background(), time.Now(), "From: A\n\nOlá."); err != nil {
			t.Fatalf("SuggestSnooze(%q): %v", tt.lang, err)
		}
		if !strings.Contains(fp.gotSystem, tt.want) {
			t.Fatalf("lang %q: prompt missing %q: %q", tt.lang, tt.want, fp.gotSystem)
		}
		if !strings.Contains(fp.gotSystem, "YYYY-MM-DD HH:MM|reason") {
			t.Fatalf("lang %q: prompt lost its output format: %q", tt.lang, fp.gotSystem)
		}
	}
}

// TestLanguageReported is what Preferences and the Translate action read back:
// unset reads as the default, not as "".
func TestLanguageReported(t *testing.T) {
	a := NewAssistant(&fakeProvider{})
	if got := a.Language(); got != DefaultLanguage {
		t.Fatalf("unset Language = %q, want %q", got, DefaultLanguage)
	}
	a.SetLanguage(" Russian ")
	if got := a.Language(); got != "Russian" {
		t.Fatalf("Language = %q, want Russian", got)
	}
	a.SetLanguage("")
	if got := a.Language(); got != DefaultLanguage {
		t.Fatalf("cleared Language = %q, want %q", got, DefaultLanguage)
	}
}

// TestAnalyzeEmailVerdictLanguage pins the verdict line's treatment: in English
// the three judgements are given as literals, and off English they are described
// as meanings instead — a model handed English literals copies them, heading a
// Russian card with an English verdict.
func TestAnalyzeEmailVerdictLanguage(t *testing.T) {
	for _, tt := range []struct {
		lang     string
		literals bool
	}{
		{"", true},
		{"English", true},
		{"Russian", false},
		{LanguageMatch, false},
	} {
		fp := &fakeProvider{chunks: []Chunk{{Text: "ok"}}}
		a := NewAssistant(fp)
		a.SetLanguage(tt.lang)
		if _, err := a.AnalyzeEmail(context.Background(), "From: A\n\nOlá."); err != nil {
			t.Fatalf("AnalyzeEmail(%q): %v", tt.lang, err)
		}
		if got := strings.Contains(fp.gotSystem, "'Verdict: Looks legitimate'"); got != tt.literals {
			t.Fatalf("lang %q: English verdict literals=%v, want %v: %q", tt.lang, got, tt.literals, fp.gotSystem)
		}
		// Whatever the language, the reply must still be a verdict line then reasons.
		if !strings.Contains(fp.gotSystem, "first line") || !strings.Contains(fp.gotSystem, "bullet points") {
			t.Fatalf("lang %q: prompt lost its reply shape: %q", tt.lang, fp.gotSystem)
		}
	}
}
