package agy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"strings"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/proc"
)

func Args(cfg config.Config, opts agytypes.Options) []string {
	outputFormat := opts.OutputFormat
	if outputFormat == "" {
		outputFormat = "json"
	}
	// Client prompts are untrusted text: never let a leading "/" expand into an agy
	// slash command or skill (e.g. "/usage", plugin commands).
	args := []string{"--output-format", outputFormat, "--print-timeout", cfg.PrintTimeout, "--disable-slash-commands"}
	if cfg.DangerouslySkipPermissions {
		args = append(args, "--dangerously-skip-permissions")
	}
	if cfg.Sandbox {
		args = append(args, "--sandbox")
	}
	if DeniesNativeTools(cfg) {
		args = append(args, "--settings", nativeToolDenySettings())
	}
	model := strings.TrimSpace(opts.NativeModel)
	effort := strings.TrimSpace(opts.ReasoningEffort)

	// Guard against conflicting model and effort flags (e.g. --model gemini-3.8-flash-high --effort low).
	// If the model name already specifies an effort suffix and effort differs, strip the suffix
	// so the base model is used with the desired effort flag.
	modelEffort := ExtractEffortSuffix(model)
	if modelEffort != "" && effort != "" && modelEffort != effort {
		model = StripEffortSuffix(model)
	}

	if model != "" {
		args = append(args, "--model", model)
	}
	if strings.TrimSpace(opts.ConversationID) != "" {
		args = append(args, "--conversation", strings.TrimSpace(opts.ConversationID))
	}
	if effort != "" && SupportsEffort(model) {
		args = append(args, "--effort", effort)
	}
	return args
}

func DeniesNativeTools(cfg config.Config) bool {
	return cfg.DenyNativeTools && !cfg.DangerouslySkipPermissions
}

// nativeToolDenySettings denies agy's side-effecting native tools for one print
// run. Print mode cancels the whole turn when a tool needs confirmation, while an
// explicit deny rule returns a tool error the model can recover from in the same
// turn. agy merges the allow list from settings.json, so staged-prompt reads stay
// allowed, but this list replaces settings.json deny rules for the run.
func nativeToolDenySettings() string {
	deny := make([]string, 0, len(agytypes.NativeToolDenyRules))
	for _, action := range agytypes.NativeToolDenyRules {
		deny = append(deny, action+"(*)")
	}
	raw, _ := json.Marshal(map[string]any{"permissions": map[string]any{"deny": deny}})
	return string(raw)
}

func CommandTimeout(cfg config.Config) time.Duration {
	d, err := time.ParseDuration(cfg.PrintTimeout)
	if err != nil || d <= 0 {
		d = 30 * time.Minute
	}
	return d + 30*time.Second
}

func NewCommand(ctx context.Context, cfg config.Config, opts agytypes.Options, prompt string) (*exec.Cmd, error) {
	if err := config.ValidateBinaryPath(cfg.BinaryPath); err != nil {
		return nil, pluginabi.NewError("invalid_binary", err.Error(), http.StatusBadRequest)
	}
	binPath := config.ResolveBinaryPath(cfg.BinaryPath)
	cmd := exec.CommandContext(ctx, binPath, Args(cfg, opts)...)
	if cfg.Workdir != "" {
		cmd.Dir = cfg.Workdir
	}
	config.ApplyAccountEnv(cmd, cfg)
	proc.ConfigureSysProcAttr(cmd)
	cmd.Stdin = strings.NewReader(prompt)
	return cmd, nil
}

func RunJSON(cfg config.Config, opts agytypes.Options, prompt string) (agytypes.Result, string, error) {
	return RunJSONContext(context.Background(), cfg, opts, prompt)
}

func RunJSONContext(parentCtx context.Context, cfg config.Config, opts agytypes.Options, prompt string) (result agytypes.Result, stderrText string, err error) {
	defer func() {
		err = ApplyAccountError(cfg.AccountHome, err)
	}()
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, cancel := context.WithTimeout(parentCtx, CommandTimeout(cfg))
	defer cancel()

	opts.OutputFormat = "json"
	cmd, err := NewCommand(ctx, cfg, opts, prompt)
	if err != nil {
		return agytypes.Result{}, "", err
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return agytypes.Result{}, stderr.String(), EnrichVerificationError(cfg, "", stderr.String(), ClassifyError(err, stderr.String()))
	}
	proc.Active.Add(cmd)
	errWait := cmd.Wait()
	proc.Active.Remove(cmd)
	if ctxErr := pluginabi.ContextErr(ctx); ctxErr != nil {
		return agytypes.Result{}, stderr.String(), ClassifyError(ctxErr, stderr.String())
	}

	result, errParse := ParseJSONOutput(stdout.Bytes())
	if errParse != nil {
		if errWait != nil {
			return agytypes.Result{}, stderr.String(), EnrichVerificationError(cfg, "", stderr.String(), ClassifyError(errWait, stderr.String()))
		}
		if resErr := PrintResultError("", stderr.String()); resErr != nil {
			return result, stderr.String(), EnrichVerificationError(cfg, "", stderr.String(), resErr)
		}
		return agytypes.Result{}, stderr.String(), pluginabi.NewError("invalid_upstream_response", "agy returned invalid JSON: "+errParse.Error(), http.StatusBadGateway)
	}

	if resErr := PrintResultError(result.Response, stderr.String(), result.Error); resErr != nil {
		return result, stderr.String(), EnrichVerificationError(cfg, result.ConversationID, stderr.String(), resErr)
	}
	if !strings.EqualFold(result.Status, "SUCCESS") {
		msg := strings.TrimSpace(result.Error)
		if msg == "" {
			msg = strings.TrimSpace(stderr.String())
		}
		if msg == "" {
			msg = "Antigravity CLI ended with status " + result.Status
		}
		return result, stderr.String(), EnrichVerificationError(cfg, result.ConversationID, stderr.String(), ClassifyError(errors.New(msg), stderr.String()))
	}
	if errWait != nil {
		return result, stderr.String(), EnrichVerificationError(cfg, result.ConversationID, stderr.String(), ClassifyError(errWait, stderr.String()))
	}
	return result, stderr.String(), nil
}

func ParseJSONOutput(raw []byte) (agytypes.Result, error) {
	trimmed := bytes.TrimSpace(raw)
	var result agytypes.Result
	if len(trimmed) == 0 {
		return result, fmt.Errorf("empty stdout")
	}
	if json.Unmarshal(trimmed, &result) == nil && result.Status != "" {
		result.Usage.IncludePrintCache()
		return result, nil
	}

	lines := bytes.Split(trimmed, []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		line := bytes.TrimSpace(lines[i])
		if len(line) == 0 {
			continue
		}
		result = agytypes.Result{}
		if err := json.Unmarshal(line, &result); err == nil && result.Status != "" {
			result.Usage.IncludePrintCache()
			return result, nil
		}
	}
	return agytypes.Result{}, fmt.Errorf("no terminal result object found")
}
