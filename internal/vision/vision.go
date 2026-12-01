// Package vision is the Claude step: it sends rendered tablet pages to the
// Anthropic Messages API and gets back structured JSON (core.SketchResult).
//
// Two implementations of core.Vision live here: Claude (the real API, via the
// official Go SDK) and Stub (deterministic canned output for tests and
// --dry-run).
package vision

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"github.com/rahutchinson/paper-loop/internal/core"
)

// DefaultModel is the Claude model used when Config.Model is empty.
const DefaultModel = "claude-opus-5-5"

// Config configures the Claude implementation. Zero values take the defaults
// noted on each field.
type Config struct {
	APIKey  string // Anthropic key; empty: the SDK's own resolution ($ANTHROPIC_API_KEY, ant profile)
	BaseURL string // API base URL; empty: https://api.anthropic.com (tests point this at httptest)
	Model   string // default DefaultModel

	// Effort is output_config.effort: low|medium|high|xhigh|max. Opus 5.5
	// defaults to medium server-side; reading a sketch into CAD repays more.
	SketchEffort string // default "high"

	SketchMaxTokens int // default 32000

	// MaxRetries is how many times the SDK retries 408/409/429/5xx/529
	// (overloaded) and connection errors, with exponential backoff (0.5 s
	// doubling, max 8 s, jittered) or the server's retry-after. Default 4;
	// negative means no retries.
	MaxRetries int
	// Timeout bounds each HTTP attempt. Default 15 min (non-streaming with a
	// large max_tokens needs a long one; the SDK refuses large max_tokens
	// without an explicit timeout).
	Timeout time.Duration

	// NoFallbacks turns off the server-side refusal fallback
	// (fallbacks: "default", beta server-side-fallback-2026-07-01), which
	// re-serves a request a safety classifier declined on a fallback model.
	NoFallbacks bool

	// Images.
	MaxLongEdge        int // px; default 2576 (Opus 4.7+ high-res limit). Pages larger are downscaled.
	MaxImageBytes      int // encoded bytes per image; default 3_500_000 (API limit is 5 MB)
	MaxPagesPerRequest int // default 20; a sketch with more pages is cut to this many

	HTTPClient *http.Client // default: the SDK's
	// Logf, if set, gets one line per API call (model, tokens, stop reason).
	Logf func(format string, args ...any)
}

func (c Config) withDefaults() Config {
	if c.Model == "" {
		c.Model = DefaultModel
	}
	if c.SketchEffort == "" {
		c.SketchEffort = "high"
	}
	if c.SketchMaxTokens <= 0 {
		c.SketchMaxTokens = 32000
	}
	if c.MaxRetries == 0 {
		c.MaxRetries = 4
	} else if c.MaxRetries < 0 {
		c.MaxRetries = 0
	}
	if c.Timeout <= 0 {
		c.Timeout = 15 * time.Minute
	}
	if c.MaxLongEdge <= 0 {
		c.MaxLongEdge = 2576
	}
	if c.MaxImageBytes <= 0 {
		c.MaxImageBytes = 3_500_000
	}
	if c.MaxPagesPerRequest <= 0 {
		c.MaxPagesPerRequest = 20
	}
	return c
}

var validEffort = map[string]bool{"low": true, "medium": true, "high": true, "xhigh": true, "max": true}

// Claude implements core.Vision with the Anthropic Messages API.
type Claude struct {
	cfg    Config
	client anthropic.Client
}

var _ core.Vision = (*Claude)(nil)

// New builds a Claude vision client. It does not contact the API.
func New(cfg Config) (*Claude, error) {
	cfg = cfg.withDefaults()
	if !validEffort[cfg.SketchEffort] {
		return nil, fmt.Errorf("vision: effort %q is not one of low|medium|high|xhigh|max", cfg.SketchEffort)
	}
	opts := []option.RequestOption{
		option.WithMaxRetries(cfg.MaxRetries),
		option.WithRequestTimeout(cfg.Timeout),
	}
	if cfg.APIKey != "" {
		opts = append(opts, option.WithAPIKey(cfg.APIKey))
	}
	if cfg.BaseURL != "" {
		opts = append(opts, option.WithBaseURL(cfg.BaseURL))
	}
	if cfg.HTTPClient != nil {
		opts = append(opts, option.WithHTTPClient(cfg.HTTPClient))
	}
	return &Claude{cfg: cfg, client: anthropic.NewClient(opts...)}, nil
}

// ---- errors -----------------------------------------------------------------

// ErrRefusal is returned (wrapped) when Claude declines the request.
var ErrRefusal = errors.New("vision: Claude declined the request")

// ErrTruncated is returned (wrapped) when the reply hit max_tokens.
var ErrTruncated = errors.New("vision: reply truncated at max_tokens")

// APIError is a Claude API error answer (after the SDK's own retries).
type APIError struct {
	Status int
	Err    error
}

func (e *APIError) Error() string { return fmt.Sprintf("vision: Claude API %d: %v", e.Status, e.Err) }
func (e *APIError) Unwrap() error { return e.Err }

// Temporary reports whether retrying later may succeed (429, 5xx, 529
// overloaded).
func (e *APIError) Temporary() bool { return e.Status == 429 || e.Status >= 500 }

// ---- core.Vision ------------------------------------------------------------

// ReadSketch reads a dimensioned sketch (all pages in one request) and returns
// a build123d script. The script is model-generated code: run it only in a
// sandboxed subprocess with a timeout (internal/cad does).
func (c *Claude) ReadSketch(ctx context.Context, pages []core.Page) (core.SketchResult, error) {
	return c.sketch(ctx, pages, nil, "")
}

// ReviseSketch asks Claude to fix a previous script given the runner's error
// feedback (cad.Feedback). Same pages, same output contract as ReadSketch.
func (c *Claude) ReviseSketch(ctx context.Context, pages []core.Page, prev core.SketchResult, feedback string) (core.SketchResult, error) {
	return c.sketch(ctx, pages, &prev, feedback)
}

// ReviseFromMarkup reads the handwritten markup on the "rev X" drawing
// sheet (pages) and returns prev's script revised to apply it. Same output
// contract as ReadSketch.
func (c *Claude) ReviseFromMarkup(ctx context.Context, pages []core.Page, prev core.SketchResult, rev string) (core.SketchResult, error) {
	if len(pages) == 0 {
		return core.SketchResult{}, errors.New("vision: ReviseFromMarkup needs at least one page")
	}
	return c.sketchWith(ctx, pages, markupInstruction(pages, prev, rev))
}

func (c *Claude) sketch(ctx context.Context, pages []core.Page, prev *core.SketchResult, feedback string) (core.SketchResult, error) {
	if len(pages) == 0 {
		return core.SketchResult{}, errors.New("vision: ReadSketch needs at least one page")
	}
	return c.sketchWith(ctx, pages, sketchInstruction(pages, prev, feedback))
}

func (c *Claude) sketchWith(ctx context.Context, pages []core.Page, instruction string) (core.SketchResult, error) {
	if len(pages) == 0 {
		return core.SketchResult{}, errors.New("vision: ReadSketch needs at least one page")
	}
	if len(pages) > c.cfg.MaxPagesPerRequest {
		pages = pages[:c.cfg.MaxPagesPerRequest]
	}
	blocks, err := c.pageBlocks(pages)
	if err != nil {
		return core.SketchResult{}, err
	}
	blocks = append(blocks, anthropic.NewBetaTextBlock(instruction))
	raw, err := c.call(ctx, sketchSystem, blocks, sketchSchema, c.cfg.SketchEffort, c.cfg.SketchMaxTokens)
	if err != nil {
		return core.SketchResult{}, err
	}
	return parseSketch(raw)
}

// ---- request plumbing -------------------------------------------------------

func (c *Claude) pageBlocks(pages []core.Page) ([]anthropic.BetaContentBlockParamUnion, error) {
	var blocks []anthropic.BetaContentBlockParamUnion
	for _, p := range pages {
		img, err := LoadImage(p.PNG, c.cfg.MaxLongEdge, c.cfg.MaxImageBytes)
		if err != nil {
			return nil, fmt.Errorf("vision: page %d of %q: %w", p.Index, p.DocName, err)
		}
		blocks = append(blocks,
			anthropic.NewBetaTextBlock(pageLabel(p)),
			anthropic.NewBetaImageBlock(anthropic.BetaBase64ImageSourceParam{
				Data:      img.Base64(),
				MediaType: anthropic.BetaBase64ImageSourceMediaType(img.MediaType),
			}),
		)
	}
	return blocks, nil
}

func pageLabel(p core.Page) string {
	return fmt.Sprintf("Page index %d (page %d of notebook %q):", p.Index, p.Index+1, p.DocName)
}

// call sends one request and returns the JSON text of the reply.
func (c *Claude) call(ctx context.Context, system string, blocks []anthropic.BetaContentBlockParamUnion,
	schema map[string]any, effort string, maxTokens int) (string, error) {
	params := anthropic.BetaMessageNewParams{
		Model:     anthropic.Model(c.cfg.Model),
		MaxTokens: int64(maxTokens),
		System:    []anthropic.BetaTextBlockParam{{Text: system}},
		Messages:  []anthropic.BetaMessageParam{anthropic.NewBetaUserMessage(blocks...)},
		Thinking:  anthropic.BetaThinkingConfigParamUnion{OfAdaptive: &anthropic.BetaThinkingConfigAdaptiveParam{}},
		OutputConfig: anthropic.BetaOutputConfigParam{
			Effort: anthropic.BetaOutputConfigEffort(effort),
			Format: anthropic.BetaJSONOutputFormatParam{Schema: schema},
		},
	}
	if !c.cfg.NoFallbacks {
		params.Betas = []anthropic.AnthropicBeta{anthropic.AnthropicBetaServerSideFallback2026_07_01}
		params.Fallbacks = anthropic.BetaFallbacksParamOfDefault()
	}
	msg, err := c.client.Beta.Messages.New(ctx, params)
	if err != nil {
		var apiErr *anthropic.Error
		if errors.As(err, &apiErr) {
			return "", &APIError{Status: apiErr.StatusCode, Err: err}
		}
		return "", fmt.Errorf("vision: Claude API: %w", err)
	}
	if c.cfg.Logf != nil {
		c.cfg.Logf("vision: %s in=%d out=%d stop=%s", msg.Model, msg.Usage.InputTokens, msg.Usage.OutputTokens, msg.StopReason)
	}
	switch msg.StopReason {
	case anthropic.BetaStopReasonRefusal:
		return "", fmt.Errorf("%w (category %q): %s", ErrRefusal, msg.StopDetails.Category, msg.StopDetails.Explanation)
	case anthropic.BetaStopReasonMaxTokens:
		return "", fmt.Errorf("%w (%d); raise the max_tokens setting", ErrTruncated, maxTokens)
	}
	var sb strings.Builder
	for _, b := range msg.Content {
		if b.Type == "text" {
			sb.WriteString(b.Text)
		}
	}
	text := strings.TrimSpace(sb.String())
	if text == "" {
		return "", fmt.Errorf("vision: reply had no text (stop %s)", msg.StopReason)
	}
	return text, nil
}

// ---- reply parsing ----------------------------------------------------------

type wireDim struct {
	Feature string  `json:"feature"`
	ValueMM float64 `json:"value_mm"`
	Source  string  `json:"source"`
}

type wireSketch struct {
	PartName    string    `json:"part_name"`
	Summary     string    `json:"summary"`
	Dimensions  []wireDim `json:"dimensions"`
	Assumptions []string  `json:"assumptions"`
	Questions   []string  `json:"questions"`
	Build123d   string    `json:"build123d"`
	Final       bool      `json:"final"`
}

var nonIdent = regexp.MustCompile(`[^a-z0-9]+`)

// SnakeName normalises a part name to snake_case ([a-z][a-z0-9_]*), "part"
// if nothing usable is left.
func SnakeName(s string) string {
	s = strings.Trim(nonIdent.ReplaceAllString(strings.ToLower(s), "_"), "_")
	if s == "" {
		return "part"
	}
	if s[0] >= '0' && s[0] <= '9' {
		s = "part_" + s
	}
	if len(s) > 60 {
		s = strings.TrimRight(s[:60], "_")
	}
	return s
}

func parseSketch(raw string) (core.SketchResult, error) {
	var w wireSketch
	if err := json.Unmarshal([]byte(raw), &w); err != nil {
		return core.SketchResult{}, fmt.Errorf("vision: sketch JSON: %w", err)
	}
	script := strings.TrimSpace(stripFence(w.Build123d))
	if script == "" {
		return core.SketchResult{}, errors.New("vision: sketch reply has no build123d script")
	}
	var sb strings.Builder
	sb.WriteString(strings.TrimSpace(w.Summary))
	if len(w.Dimensions) > 0 {
		sb.WriteString("\n\nDimensions (mm):\n")
		for _, d := range w.Dimensions {
			src := "read"
			if d.Source == "assumed" {
				src = "assumed"
			}
			fmt.Fprintf(&sb, "- %s: %g (%s)\n", strings.TrimSpace(d.Feature), d.ValueMM, src)
		}
	}
	if as := nonEmpty(w.Assumptions); len(as) > 0 {
		sb.WriteString("\nAssumptions:\n")
		for _, a := range as {
			sb.WriteString("- " + a + "\n")
		}
	}
	return core.SketchResult{
		PartName:  SnakeName(w.PartName),
		Summary:   strings.TrimSpace(sb.String()),
		Build123d: script + "\n",
		Questions: strings.Join(nonEmpty(w.Questions), "\n"),
		Final:     w.Final,
	}, nil
}

// stripFence removes a ```python fence if the model wrapped the script in one.
func stripFence(s string) string {
	t := strings.TrimSpace(s)
	if !strings.HasPrefix(t, "```") {
		return s
	}
	t = strings.TrimPrefix(t, "```")
	if i := strings.IndexByte(t, '\n'); i >= 0 {
		t = t[i+1:]
	}
	return strings.TrimSuffix(strings.TrimSpace(t), "```")
}

func nonEmpty(xs []string) []string {
	var out []string
	for _, x := range xs {
		if x = strings.TrimSpace(x); x != "" {
			out = append(out, x)
		}
	}
	return out
}

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		s = string(r[:n-1]) + "…"
	}
	return s
}
