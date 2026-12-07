// Package hayabusa implements the Hayabusa evidence-processing module.
package hayabusa

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"time"

	"github.com/a-h/templ"
	"github.com/mattn/go-shellwords"
	"github.com/sprungknoedl/dagobert/internal/model"
	"github.com/sprungknoedl/dagobert/internal/modules/utils"
)

// RulesDir holds the Sigma rule set fetched by `hayabusa update-rules`, which
// UpdateAssets shells out to.
var RulesDir = filepath.Join(model.VendorDir, "hayabusa", "rules")

type Module struct {
	args []string
}

func NewModule() *Module {
	return &Module{}
}

func (m *Module) Name() string {
	return "Hayabusa"
}

func (m *Module) Description() string {
	return "Hayabusa (隼) is a sigma-based threat hunting and fast forensics timeline generator for Windows event logs."
}

func (m *Module) Supports(obj any) bool {
	if e, ok := obj.(model.Evidence); ok {
		ext := filepath.Ext(e.Name)
		return ext == ".evtx" || ext == ".zip"
	}
	return false
}

func (m *Module) Validate() (model.Module, error) {
	var err error
	_, m.args, err = shellwords.ParseWithEnvs(os.Getenv("MODULE_HAYABUSA"))
	m.args = slices.Clip(m.args) // jobs append to m.args[1:] concurrently; no shared spare capacity
	if err != nil {
		err = fmt.Errorf("invalid command in MODULE_HAYABUSA: %w", err)
		slog.Warn("validating module prerequisites failed", "module", m.Name(), "err", err)
		return nil, err
	}
	if len(m.args) < 1 {
		slog.Info("module disabled, not configured", "module", m.Name())
		return nil, errors.New("MODULE_HAYABUSA is not set, module disabled")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	slog.Info("validating module prerequisites", "module", m.Name())
	cmd := exec.CommandContext(ctx, m.args[0], append(m.args[1:], "help")...)
	if out, err := cmd.CombinedOutput(); err != nil {
		err = fmt.Errorf("command %q is not runnable: %w", m.args[0], err)
		slog.Warn("validating module prerequisites failed", "module", m.Name(), "err", err)
		_, _ = os.Stderr.Write(out) //nolint:errcheck // best-effort diagnostic dump; err is already captured and returned
		return nil, err
	}

	if _, err := os.Stat(RulesDir); err != nil {
		err = fmt.Errorf("rules directory %q: %w", RulesDir, err)
		slog.Warn("validating module prerequisites failed", "module", m.Name(), "err", err)
		return nil, err
	}

	return m, nil
}

// UpdateAssets shells out to `hayabusa update-rules` to fetch/refresh the
// Sigma rule set into RulesDir.
func (m *Module) UpdateAssets(ctx context.Context) error {
	args, err := shellwords.Parse(os.Getenv("MODULE_HAYABUSA"))
	if err != nil {
		return fmt.Errorf("invalid command in MODULE_HAYABUSA: %w", err)
	}
	if len(args) < 1 {
		slog.Info("module disabled, skipping asset fetch", "module", m.Name())
		return nil
	}

	if err := os.MkdirAll(filepath.Dir(RulesDir), 0755); err != nil {
		return err
	}

	cmd := exec.CommandContext(ctx, args[0], append(args[1:], "update-rules", "--rules", RulesDir)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		_, _ = os.Stderr.Write(out) //nolint:errcheck // best-effort diagnostic dump; err is already captured and returned
		return fmt.Errorf("command %q failed: %w", args[0], err)
	}
	return nil
}

func (m *Module) Run(ctx context.Context, store *model.Store, job *model.Job) error {
	evidence, err := utils.GuardEvidenceRun(m, job)
	if err != nil {
		return err
	}

	src := utils.Filepath(evidence)
	dst := src + ".hayabusa.jsonl"

	input, cleanup, err := utils.EvtxInput(evidence)
	if err != nil {
		return err
	}
	defer cleanup()

	inputFlag := "--file"
	if filepath.Ext(evidence.Name) == ".zip" {
		inputFlag = "--directory"
	}

	cmd := exec.CommandContext(ctx, m.args[0], append(m.args[1:],
		"json-timeline",
		"--JSONL-output",
		"--RFC-3339",
		"--UTC",
		"--no-wizard",
		"--clobber",
		"--min-level", "informational",
		"--profile", "timesketch-verbose",
		"--rules", RulesDir,
		"--rules-config", filepath.Join(RulesDir, "config"),
		inputFlag, input,
		"--output", dst,
	)...)

	slog.Debug("running command", "module", m.Name(), "args", cmd.Args)
	// TODO: output is discarded on success; to persist it, capture it here and store it
	// somewhere on Job (no field for this today - would need a new column/migration or a
	// log file under data/) instead of dropping it.
	out, err := cmd.CombinedOutput()
	if err != nil {
		_, _ = os.Stderr.Write(out) //nolint:errcheck // best-effort diagnostic dump; err is already captured and returned
		// try to clean up
		if rerr := os.Remove(dst); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			slog.Warn("failed to remove partial output file", "module", m.Name(), "err", rerr, "path", dst)
		}
		return err
	}

	if err := utils.AddFromFS(store, model.Evidence{
		CaseID: evidence.CaseID,
		Type:   "Logs",
		Name:   filepath.Base(dst),
		Source: evidence.Source,
		Notes:  "module-hayabusa",
	}, m.Name()); err != nil {
		return err
	}

	return nil
}

func (m *Module) RenderSettings() templ.Component {
	return templ.ComponentFunc(func(ctx context.Context, w io.Writer) error { return nil })
}
