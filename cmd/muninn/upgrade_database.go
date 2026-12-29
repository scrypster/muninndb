package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"time"

	"github.com/scrypster/muninndb/internal/v2/upgrade"
)

const updateProtocol = 1

type databaseUpdate struct {
	Protocol int
	Dir      string
	Update   upgrade.Update
	Trial    bool
}

func newDatabaseUpdate(dir, from, to string) databaseUpdate {
	var nonce [16]byte
	rand.Read(nonce[:])
	return databaseUpdate{Protocol: updateProtocol, Dir: dir, Update: upgrade.Update{ID: hex.EncodeToString(nonce[:]), FromBinary: from, TargetBinary: to}}
}

func candidateDatabaseUpdate(in io.Reader, out io.Writer, at time.Time) error {
	var req databaseUpdate
	if err := json.NewDecoder(io.LimitReader(in, 64<<10)).Decode(&req); err != nil {
		return err
	}
	if req.Protocol != updateProtocol || req.Dir == "" {
		return errors.New("incompatible database upgrade protocol")
	}
	if req.Trial {
		target := upgrade.NewTarget()
		plan, err := upgrade.PreflightUpdate(req.Dir, target)
		if err != nil {
			return err
		}
		if !plan.Present {
			return errors.New("v2 database disappeared during upgrade")
		}
		err = upgrade.RunTrial(req.Dir, req.Update, upgrade.Options{Target: target, AppliedAt: at}, plan.Workspace, target.CheckIndexes)
		if err != nil {
			return err
		}
	}
	return json.NewEncoder(out).Encode(updateProtocol)
}

func (req databaseUpdate) prepare(candidate string, stop func() error) (upgrade.UpdatePlan, error) {
	present, err := upgrade.EstimateUpdate(req.Dir)
	if err != nil {
		return upgrade.UpdatePlan{}, err
	}
	if present && candidate != "" {
		if err := req.run(candidate, daemonMigratingTimeout()); err != nil {
			return upgrade.UpdatePlan{}, err
		}
	}
	if err := stop(); err != nil {
		return upgrade.UpdatePlan{}, err
	}
	plan, err := upgrade.PreflightUpdate(req.Dir, upgrade.NewTarget())
	if err == nil && present && !plan.Present {
		return plan, errors.New("v2 database disappeared during upgrade")
	}
	return plan, err
}

func (req databaseUpdate) run(candidate string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, candidate, "__v2-update")
	data, err := json.Marshal(req)
	if err != nil {
		return err
	}
	cmd.Stdin = bytes.NewReader(data)
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return fmt.Errorf("database upgrade: %w: %s", err, exit.Stderr)
		}
		return err
	}
	var protocol int
	if json.Unmarshal(out, &protocol) != nil || protocol != updateProtocol {
		return errors.New("candidate does not support database upgrade protocol")
	}
	return nil
}

func (req databaseUpdate) trial(candidate string, plan upgrade.UpdatePlan) error {
	if !plan.Present {
		return nil
	}
	req.Trial = true
	if err := req.run(candidate, daemonMigratingTimeout()); err != nil {
		return errors.Join(err, upgrade.ResumePending(req.Dir))
	}
	return nil
}
