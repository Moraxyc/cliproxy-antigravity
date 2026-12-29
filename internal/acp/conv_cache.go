package acp

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/golang-lru/v2/simplelru"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/openai"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

// Session reuse: Antigravity only hits its prompt cache inside one session, so a finished turn stays
// open under a fingerprint of the transcript the client will resend and the next turn continues it.

type Conv struct {
	client    *acpClient
	sessionID string
	lastUsed  time.Time
	lastUsage *acpCacheMetricsUsage
	idleTTL   time.Duration
	// note prefixes the next follow-up. parked marks a session kept after a
	// rejected tool batch; a lineage parks once so a repeating failure starts fresh.
	note   string
	parked bool
	// fingerprint holds short hashes of the transcript that stored this session.
	// Used only for replay diagnostics and never contains request content.
	fingerprint transcriptFingerprint
}

// Notes for the next attempt after a rejected tool batch. Neither claims the
// rejected calls ran: the client received none of them.
const (
	failedRetryNote    = "[The previous attempt at this turn failed before reaching the client, and no tool call from it was executed. The same messages follow again; answer them now.]\n\n"
	failedContinueNote = "[Your previous reply failed: the client received only its leading text, and no tool call from it was executed. Continue from the messages below.]\n\n"
	failedNoticeNote   = "[The previous attempt at this turn failed before reaching the client, and no tool call from it was executed. The client's messages since then follow; answer the latest one.]\n\n"
)

func (c *Conv) ttl() time.Duration {
	if c != nil && c.idleTTL > 0 {
		return c.idleTTL
	}
	return config.DefaultACPSessionIdleTTL
}

func (c *Conv) expired(now time.Time) bool {
	return now.Sub(c.lastUsed) > c.ttl()
}

func acpSessionCacheSize() int {
	if n := config.Current().ACPSessionCacheSize; n > 0 {
		return n
	}
	return config.DefaultACPSessionCacheSize
}

func newConvLRU(limit int) *simplelru.LRU[string, *Conv] {
	if limit <= 0 {
		limit = config.DefaultACPSessionCacheSize
	}
	lru, err := simplelru.NewLRU[string, *Conv](limit+1, nil)
	if err != nil {
		panic(err)
	}
	return lru
}

var acpConvs = struct {
	sync.Mutex
	lru      *simplelru.LRU[string, *Conv]
	inFlight map[*Conv]string
	cap      int
}{
	lru:      newConvLRU(config.DefaultACPSessionCacheSize),
	inFlight: map[*Conv]string{},
	cap:      config.DefaultACPSessionCacheSize,
}

func setConvFingerprint(c *Conv, fp transcriptFingerprint) {
	if c == nil {
		return
	}
	acpConvs.Lock()
	c.fingerprint = fp
	acpConvs.Unlock()
}

func convFingerprintCopy(c *Conv) transcriptFingerprint {
	if c == nil {
		return transcriptFingerprint{}
	}
	acpConvs.Lock()
	fp := c.fingerprint
	acpConvs.Unlock()
	return fp
}

func evictionReason(c *Conv) string {
	if c != nil && c.client != nil && !c.client.alive() {
		return "worker_lost"
	}
	return "session_evicted"
}

func forgetInFlightConv(c *Conv) {
	if c == nil {
		return
	}
	acpConvs.Lock()
	delete(acpConvs.inFlight, c)
	if c.sessionID != "" {
		for v := range acpConvs.inFlight {
			if v.sessionID == c.sessionID {
				delete(acpConvs.inFlight, v)
			}
		}
	}
	acpConvs.Unlock()
}

func convAlive(c *Conv, poolGen uint64) bool {
	if c == nil || c.client == nil || !c.client.alive() {
		return false
	}
	return !c.client.pooled || c.client.generation == poolGen
}

func closeEvictedConvs(evict []*Conv) {
	for _, v := range evict {
		forgetInFlightConv(v)
	}
	for _, v := range evict {
		v := v
		if v == nil || v.client == nil {
			continue
		}
		pluginabi.SafeGo("closeConv", func() { v.client.closeSession(v.sessionID) })
	}
}

// sweepConvsLocked removes expired or dead sessions other than keep and returns them for closing.
// The caller holds acpConvs and closes the returned sessions after unlocking.
func sweepConvsLocked(keep *Conv, now time.Time, poolGen uint64) []*Conv {
	var evict []*Conv
	for _, k := range acpConvs.lru.Keys() {
		v, ok := acpConvs.lru.Peek(k)
		if !ok || v == keep {
			continue
		}
		if v.expired(now) || !convAlive(v, poolGen) {
			acpConvs.lru.Remove(k)
			evict = append(evict, v)
		}
	}
	return evict
}

// TakeConv removes the conversation stored under key, so two requests never share a live turn.
// Expiry is enforced here as well as on insertion: after a quiet period nothing else has swept
// the cache, and an expired session must not be resumed.
func TakeConv(key string) *Conv {
	now := time.Now()
	poolGen := PoolGeneration()
	acpConvs.Lock()
	c, ok := acpConvs.lru.Peek(key)
	if ok {
		acpConvs.lru.Remove(key)
	}
	evict := sweepConvsLocked(nil, now, poolGen)
	if ok && c != nil {
		if c.expired(now) || !convAlive(c, poolGen) {
			evict = append(evict, c)
			c = nil
		} else {
			acpConvs.inFlight[c] = key
		}
	}
	acpConvs.Unlock()
	for _, v := range evict {
		rememberClosedConv(v, evictionReason(v))
	}
	closeEvictedConvs(evict)
	return c
}

func syncConvLRUCapLocked(limit int) {
	if acpConvs.cap < limit {
		acpConvs.lru.Resize(limit + 1)
		acpConvs.cap = limit
	}
}

func trimConvLRULocked(limit int, evict *[]*Conv) {
	for acpConvs.lru.Len() > limit {
		if _, oldest, ok := acpConvs.lru.RemoveOldest(); ok {
			*evict = append(*evict, oldest)
		}
	}
	if acpConvs.cap != limit {
		acpConvs.lru.Resize(limit + 1)
		acpConvs.cap = limit
	}
}

// SetConvCacheSize applies acp_session_cache_size, trimming right away when lowered instead
// of waiting for the next insertion. SetConfig calls it after updating config.
func SetConvCacheSize(limit int) {
	if limit <= 0 {
		limit = config.DefaultACPSessionCacheSize
	}
	var evict []*Conv
	acpConvs.Lock()
	syncConvLRUCapLocked(limit)
	trimConvLRULocked(limit, &evict)
	acpConvs.Unlock()
	for _, v := range evict {
		rememberClosedConv(v, evictionReason(v))
	}
	closeEvictedConvs(evict)
}

func convLimitLocked() int {
	if acpConvs.cap > 0 {
		return acpConvs.cap
	}
	return config.DefaultACPSessionCacheSize
}

func PutConv(key string, c *Conv) {
	poolGen := PoolGeneration()
	now := time.Now()
	c.lastUsed = now
	var evict []*Conv
	var replaced []*Conv
	acpConvs.Lock()
	limit := convLimitLocked()
	if old, ok := acpConvs.lru.Peek(key); ok && old != nil && old != c {
		replaced = append(replaced, old)
	}
	for v, k := range acpConvs.inFlight {
		if v == c || k == key || (c.sessionID != "" && v.sessionID == c.sessionID) {
			delete(acpConvs.inFlight, v)
		}
	}
	acpConvs.lru.Add(key, c)
	fp := c.fingerprint
	evict = append(evict, sweepConvsLocked(c, now, poolGen)...)
	trimConvLRULocked(limit, &evict)
	acpConvs.Unlock()
	forgetClosedConv(fp)
	for _, v := range evict {
		rememberClosedConv(v, evictionReason(v))
	}
	closeEvictedConvs(append(replaced, evict...))
}

// RestoreConv puts an unused conversation back unless a newer entry already replaced key.
func RestoreConv(key string, c *Conv) {
	if c == nil {
		return
	}
	if !convAlive(c, PoolGeneration()) {
		forgetInFlightConv(c)
		return
	}
	var evict []*Conv
	acpConvs.Lock()
	delete(acpConvs.inFlight, c)
	limit := convLimitLocked()
	if existing, ok := acpConvs.lru.Peek(key); !ok || existing == nil {
		c.lastUsed = time.Now()
		acpConvs.lru.Add(key, c)
		trimConvLRULocked(limit, &evict)
	} else if existing != c {
		evict = append(evict, c)
	}
	acpConvs.Unlock()
	closeEvictedConvs(evict)
}

func DropAllConvs() {
	limit := acpSessionCacheSize()
	acpConvs.Lock()
	acpConvs.lru = newConvLRU(limit)
	acpConvs.inFlight = map[*Conv]string{}
	acpConvs.cap = limit
	acpConvs.Unlock()
	clearClosedConvs()
}

// CloseAllConvs clears the in-memory session cache and closes live sessions without stopping residents.
func CloseAllConvs() {
	limit := acpSessionCacheSize()
	acpConvs.Lock()
	old := acpConvs.lru.Values()
	acpConvs.lru = newConvLRU(limit)
	acpConvs.inFlight = map[*Conv]string{}
	acpConvs.cap = limit
	acpConvs.Unlock()
	clearClosedConvs()
	for _, v := range old {
		v := v
		if v != nil && v.client != nil && v.client.in != nil && v.client.alive() {
			pluginabi.SafeGo("closeConv", func() { v.client.closeSession(v.sessionID) })
		}
	}
}

func thinConvScope(cfg config.Config, opts agytypes.Options) string {
	scope := config.ModeACPThin + "\x00" + cfg.AccountHome + "\x00" + cfg.Workdir + "\x00" + opts.NativeModel + "\x00" + opts.ReasoningEffort
	if opts.WebSearch {
		scope += "\x00web-search"
	}
	return scope
}

func fatConvScope(cfg config.Config, opts agytypes.Options) string {
	scope := config.ModeACPFat + "\x00" + cfg.AccountHome + "\x00" + cfg.Workdir + "\x00" + opts.NativeModel + "\x00" + opts.ReasoningEffort
	if opts.WebSearch {
		scope += "\x00web-search"
	}
	if cfg.DisableSystemPromptAppend {
		scope += "\x00sys=inline"
	}
	if sk := cfg.SensitiveConfigKey(); sk != "" {
		scope += "\x00sens=" + sk
	}
	return scope
}

func ConvScope(cfg config.Config, opts agytypes.Options) string {
	if cfg.IsACPThin() {
		return thinConvScope(cfg, opts)
	}
	return fatConvScope(cfg, opts)
}

// TranscriptKey fingerprints a conversation independent of account/model scope so the
// scheduler can softly pin follow-up turns to the account holding the warm ACP session.
func TranscriptKey(tools []json.RawMessage, messages []openai.Message) string {
	return ConvKey("", tools, messages)
}

// emptyRetryNote prefixes the resent messages when a client retries a turn that ended empty.
const emptyRetryNote = "[The previous attempt at this turn ended without a reply. The same messages follow again; answer them now.]\n\n"

// ConvKey fingerprints a transcript for acp-fat (ignoring Magic Context §N§ tags).
func ConvKey(scope string, tools []json.RawMessage, messages []openai.Message) string {
	return ConvKeyWithOptions(scope, tools, messages, true)
}

// ThinConvKey fingerprints a transcript for acp-thin (upstream-aligned, without Magic Context stripping).
func ThinConvKey(scope string, tools []json.RawMessage, messages []openai.Message) string {
	return ConvKeyWithOptions(scope, tools, messages, false)
}

// RetryKey fingerprints a whole submitted transcript for a session kept after an empty reply.
// The scope marker keeps it apart from the keys of finished turns, which always end with a reply.
// The new turn's content is also hashed verbatim: ConvKeyWithOptions drops whitespace so echoed
// replies match, but a whitespace-only edit to the unanswered turn is a different request and must not reuse it.
func RetryKey(scope string, tools []json.RawMessage, messages []openai.Message, stripMagicTags bool) string {
	h := sha256.New()
	h.Write([]byte(ConvKeyWithOptions(scope+"\x00empty-retry", tools, messages, stripMagicTags)))
	for _, m := range messages[openai.LastAssistantIndex(messages)+1:] {
		h.Write([]byte{0})
		h.Write([]byte(canonContent(m.Content)))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func canKeepEmptyRetry(messages []openai.Message, fullPromptStaged bool) bool {
	if fullPromptStaged {
		return false
	}
	last := openai.LastAssistantIndex(messages)
	return last >= 0 && last < len(messages)-1
}

// ConvKeyWithOptions fingerprints a transcript. It ignores what proxies rewrite on the way back
// (tool call IDs, whitespace, argument key order, text-vs-block content) so a client echo matches.
func ConvKeyWithOptions(scope string, tools []json.RawMessage, messages []openai.Message, stripMagicTags bool) string {
	h := sha256.New()
	write := func(s string) {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}
	write(scope)
	// A client may enumerate the same functions in a different order on each turn.
	// Sort only the fingerprint, never the prompt or the transcript itself.
	specs := make([]string, len(tools))
	for i, t := range tools {
		specs[i] = canonJSON(t)
	}
	sort.Strings(specs)
	for _, spec := range specs {
		write(spec)
	}
	write("\x1e")
	for _, m := range messages {
		write(openai.CanonRole(m.Role))
		write(canonText(m.Content, stripMagicTags))
		for _, call := range canonToolCalls(m.ToolCalls) {
			write(call)
		}
		write("\x1e")
	}
	return hex.EncodeToString(h.Sum(nil))
}

func canonContent(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []map[string]any
	if json.Unmarshal(raw, &blocks) != nil {
		return string(raw)
	}
	var parts []string
	for _, block := range blocks {
		if text, ok := block["text"].(string); ok {
			parts = append(parts, text)
			continue
		}
		encoded, _ := json.Marshal(block)
		sum := sha256.Sum256(encoded)
		parts = append(parts, "[block "+hex.EncodeToString(sum[:8])+"]")
	}
	return strings.Join(parts, "")
}

// canonText drops all whitespace: streamed replies come back split into parts at arbitrary points,
// sometimes mid-word, so only the non-space characters are stable.
func canonText(raw json.RawMessage, stripMagicTags bool) string {
	s := canonContent(raw)
	if stripMagicTags {
		s = magicContextTagRe.ReplaceAllString(s, "")
	}
	return strings.Join(strings.Fields(s), "")
}

var magicContextTagRe = regexp.MustCompile(`§\d+(?:">)?§`)

func canonToolCalls(raw json.RawMessage) []string {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var calls []struct {
		Function struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		} `json:"function"`
	}
	if json.Unmarshal(raw, &calls) != nil {
		return []string{canonJSON(raw)}
	}
	out := make([]string, 0, len(calls))
	for _, c := range calls {
		out = append(out, c.Function.Name+"("+canonJSON(json.RawMessage(openai.NormalizeArguments(c.Function.Arguments)))+")")
	}
	sort.Strings(out)
	return out
}

// canonJSON re-encodes JSON with sorted object keys; invalid JSON is returned trimmed.
func canonJSON(raw json.RawMessage) string {
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber() // Schema limits and tool arguments can exceed float64 precision.
	if !json.Valid(raw) || dec.Decode(&v) != nil {
		return strings.TrimSpace(string(raw))
	}
	out, _ := json.Marshal(v)
	return string(out)
}

var convDebugMu sync.Mutex

// convDebug appends one JSON line when conv_debug_file is set; it holds message excerpts, so it is
// meant for short troubleshooting sessions only.
func convDebug(path string, event map[string]any) {
	if path == "" {
		return
	}
	event["time"] = time.Now().Format(time.RFC3339Nano)
	line, err := json.Marshal(event)
	if err != nil {
		return
	}
	convDebugMu.Lock()
	defer convDebugMu.Unlock()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(line, '\n'))
}

func describeMessages(messages []openai.Message, stripMagicTags bool) []map[string]any {
	out := make([]map[string]any, 0, len(messages))
	for _, m := range messages {
		text := canonText(m.Content, stripMagicTags)
		calls := strings.Join(canonToolCalls(m.ToolCalls), ";")
		sum := sha256.Sum256([]byte(openai.CanonRole(m.Role) + "\x00" + text + "\x00" + calls))
		head, tail := text, ""
		if len(text) > 80 {
			head, tail = text[:80], text[len(text)-40:]
		}
		entry := map[string]any{"role": openai.CanonRole(m.Role), "sha": hex.EncodeToString(sum[:6]), "len": len(text), "head": head}
		if tail != "" {
			entry["tail"] = tail
		}
		if calls != "" {
			if len(calls) > 160 {
				calls = calls[:160]
			}
			entry["calls"] = calls
		}
		if len(m.Content) > 0 && m.Content[0] == '[' {
			entry["blocks"] = true
		}
		out = append(out, entry)
	}
	return out
}
