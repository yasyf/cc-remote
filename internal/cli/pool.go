package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/spf13/cobra"

	"github.com/yasyf/cc-remote/internal/providers"
	"github.com/yasyf/cc-remote/internal/remote"
	"github.com/yasyf/cc-remote/internal/state"
	"github.com/yasyf/cc-remote/internal/workspace"
)

const liveStepScript = `for d in "` + remote.StateDir + `/steps"/*; do [ -d "$d" ] || continue; [ -e "$d/exit" ] && continue; pid=$(cat "$d/pid" 2>/dev/null) || continue; [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null && exit 0; done; exit 1`

type poolClaim struct {
	Workspace  string         `json:"workspace"`
	Machine    string         `json:"machine"`
	Allocation string         `json:"allocation"`
	Replenish  *orcaReplenish `json:"replenish"`
}

func newPoolCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "pool", Short: "Hand out the warm pool's Sprite workspaces, with no Orca task or worker"}
	cmd.AddCommand(newPoolClaimCmd())
	return cmd
}

func newPoolClaimCmd() *cobra.Command {
	var flags selection
	var ref string
	cmd := &cobra.Command{
		Use:   "claim <lane>",
		Short: "Claim an unused warm workspace for a lane, or create one under the lane's name, and print it as JSON",
		Long: `claim takes the first unused warm workspace of the selected Sprite provider and profile for the lane, as
orca prepare --warm does, checks out the requested ref on it while it holds the claim, and starts no Orca
runtime, task or worker. If a healthy workspace is already held under the lane's name, claim reuses it (skipping
the checkout if a step is already running on it) and returns the same output; if a leftover under that name is
confirmed incomplete or unusable, claim removes and replaces it, while transient reuse errors leave the workspace
untouched. With no warm workspace ready it creates a workspace named after the lane. Either way it starts a
detached orca pool fill to top the pool back up, and prints the workspace, its machine, and whether it was warm or
created. The caller runs its commands with step and ends with destroy, after which the next fill reaps the
record.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			session, err := flags.open()
			if err != nil {
				return err
			}
			if err := warmable(session); err != nil {
				return err
			}
			if ref == "" {
				ref = session.Config.Ref
			}
			claimed, err := claimWorkspace(cmd.Context(), session, args[0], ref)
			if err != nil {
				return err
			}
			return emit(cmd.OutOrStdout(), claimed)
		},
	}
	flags.bind(cmd)
	cmd.Flags().StringVar(&ref, "ref", "", "branch or tag the workspace checks out (default config.ref)")
	return cmd
}

func claimWorkspace(ctx context.Context, session *workspace.Session, lane, ref string) (poolClaim, error) {
	pool := openPool(session)
	unlock, err := claimTask(pool.dir, lane)
	if err != nil {
		return poolClaim{}, err
	}
	defer unlock()
	if err := (workspace.Source{Ref: ref}).Validate(); err != nil {
		return poolClaim{}, err
	}
	if reused, err := pool.reuseHeld(ctx, lane, ref); err != nil || reused != nil {
		if err != nil {
			return poolClaim{}, err
		}
		return *reused, nil
	}
	if reused, err := pool.reuseNamed(ctx, lane, ref); err != nil || reused != nil {
		if err != nil {
			return poolClaim{}, err
		}
		return *reused, nil
	}
	member, release, err := pool.claim(ctx, lane, ref)
	if err != nil {
		return poolClaim{}, err
	}
	claimed := poolClaim{Replenish: pool.replenish()}
	if member != nil {
		defer release()
		result, err := session.Reuse(ctx, member.Name, workspace.Source{Ref: ref})
		if err := errors.Join(err, pool.settle(member, nil, err)); err != nil {
			return poolClaim{}, err
		}
		claimed.Workspace, claimed.Machine, claimed.Allocation = member.Name, result.Machine, allocationWarm
		return claimed, nil
	}
	result, err := session.Create(ctx, lane, workspace.Source{Ref: ref})
	if err != nil {
		return poolClaim{}, err
	}
	claimed.Workspace, claimed.Machine, claimed.Allocation = result.Name, result.Machine, allocationCreated
	return claimed, nil
}

func (p *orcaPool) reuseHeld(ctx context.Context, lane, ref string) (*poolClaim, error) {
	records, err := p.records()
	if err != nil {
		return nil, err
	}
	var held []*orcaMember
	for _, member := range records {
		if member.Name == lane {
			return nil, fmt.Errorf("%s names a warm pool workspace, not a lane; request the worker under a lane name of its own", lane)
		}
		if member.Lane != lane || member.State == memberStopped || member.State == memberReleased {
			continue
		}
		started, err := p.startedWorker(member)
		if err != nil {
			return nil, err
		}
		if !started {
			continue
		}
		switch _, err := os.Lstat(p.dir.Orca(member.Name)); {
		case err == nil:
			return nil, fmt.Errorf("lane %s already claimed warm workspace %s, now %s; a lane gets one first worker until cc-remote orca stop %s stops it", lane, member.Name, member.State, lane)
		case !errors.Is(err, fs.ErrNotExist):
			return nil, err
		}
		if member.Provider != p.session.Kind || member.Profile != p.session.Profile {
			return nil, fmt.Errorf("lane %s already claimed %s/%s warm workspace %s, not %s/%s", lane, member.Provider, member.Profile, member.Name, p.session.Kind, p.session.Profile)
		}
		held = append(held, member)
	}
	for _, member := range held {
		reused, err := p.reuseMember(ctx, member.Name, lane, ref)
		if err != nil || reused != nil {
			return reused, err
		}
	}
	return nil, nil
}

func (p *orcaPool) reuseMember(ctx context.Context, name, lane, ref string) (*poolClaim, error) {
	unlock, held, err := state.TryLock(p.dir.Orca(name) + ".lock")
	if err != nil {
		return nil, err
	}
	if !held {
		return nil, fmt.Errorf("another cc-remote command holds the Orca task for %s, so this one started and changed nothing", name)
	}
	defer unlock()
	member, err := p.load(name)
	if err != nil || member == nil || member.Lane != lane || (member.State != memberClaimed && member.State != memberPrepared) {
		return nil, err
	}
	if member.Key != p.key {
		return nil, p.releaseBrokenMember(ctx, member, "it belongs to another pool key", nil)
	}
	machine, reason, err := p.inspect(ctx, member)
	if err != nil {
		return nil, err
	}
	if reason != "" {
		return nil, p.releaseBrokenMember(ctx, member, reason, nil)
	}
	live, err := hasLiveStep(ctx, p.session.Provider, machine)
	if err != nil {
		return nil, err
	}
	if live {
		if err := p.settle(member, nil, nil); err != nil {
			return nil, err
		}
		return &poolClaim{Workspace: member.Name, Machine: machine.ID, Allocation: allocationWarm, Replenish: p.replenish()}, nil
	}
	result, err := p.session.Reuse(ctx, member.Name, workspace.Source{Ref: ref})
	if err != nil {
		if !unusableReuse(ctx, err) {
			return nil, err
		}
		p.session.Log.Warn("an existing warm workspace held by the lane is unusable, so it is destroyed and replaced", "lane", lane, "workspace", member.Name, "failure", failureOf(err).describe())
		return nil, p.releaseBrokenMember(ctx, member, "its reuse check failed", err)
	}
	member.Ref = ref
	if err := p.settle(member, nil, nil); err != nil {
		return nil, err
	}
	return &poolClaim{Workspace: member.Name, Machine: result.Machine, Allocation: allocationWarm, Replenish: p.replenish()}, nil
}

func (p *orcaPool) releaseBrokenMember(ctx context.Context, member *orcaMember, reason string, cause error) error {
	destroyCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), failedStopWithin)
	defer cancel()
	record, recErr := p.session.Recorded(member.Name)
	switch {
	case errors.Is(recErr, workspace.ErrNotRecorded):
		if err := p.markMember(member.Name, memberReleased, reason, cause); err != nil {
			return err
		}
		if err := p.session.Destroy(destroyCtx, member.Name); err != nil && !errors.Is(err, workspace.ErrNotRecorded) {
			p.session.Log.Warn("removing a broken warm workspace record failed", "workspace", member.Name, "failure", failureOf(err).describe())
		}
		return nil
	case recErr != nil || record.Name != member.Name:
		return p.markMember(member.Name, memberStopped, reason, cause)
	case record.Machine == "":
		if err := p.markMember(member.Name, memberReleased, reason, cause); err != nil {
			return err
		}
		if err := cleanupUnassigned(destroyCtx, p.session, member.Name, record); err != nil {
			p.session.Log.Warn("removing an incomplete warm workspace failed", "workspace", member.Name, "failure", failureOf(err).describe())
			return p.markMember(member.Name, memberStopped, reason, cause)
		}
		return nil
	default:
		if !ownedMachine(destroyCtx, p.session.Provider, record, member.Name) {
			return p.markMember(member.Name, memberStopped, reason, cause)
		}
		if err := p.markMember(member.Name, memberReleased, reason, cause); err != nil {
			return err
		}
		if err := p.session.Destroy(destroyCtx, member.Name); err != nil && !errors.Is(err, workspace.ErrNotRecorded) {
			p.session.Log.Warn("destroying an unusable warm workspace failed, so the next fill reaps it", "workspace", member.Name, "failure", failureOf(err).describe())
		}
		return nil
	}
}

func (p *orcaPool) markMember(name string, next memberState, reason string, cause error) error {
	return p.locked(func() error {
		member, err := p.load(name)
		if err != nil || member == nil {
			return err
		}
		member.State, member.Reason = next, reason
		if cause != nil {
			member.Failure = failureOf(cause)
		}
		return p.save(member)
	})
}

func ownedMachine(ctx context.Context, provider providers.Provider, record *workspace.Record, name string) bool {
	machine, err := provider.Get(ctx, record.Machine)
	if err != nil {
		return errors.Is(err, providers.ErrNotFound)
	}
	return machine.ID == record.Machine && machine.Provider == record.Provider && machine.Labels[workspace.LabelWorkspace] == name
}

func unusableReuse(ctx context.Context, err error) bool {
	if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, workspace.ErrNotRecorded) || errors.Is(err, workspace.ErrUnverified) || errors.Is(err, providers.ErrNotFound) {
		return true
	}
	var exited *workspace.ExitError
	return errors.As(err, &exited) && exited.ExitCode() != 0
}

func hasLiveStep(ctx context.Context, provider providers.Provider, machine providers.Machine) (bool, error) {
	if machine.State != providers.StateRunning {
		return false, nil
	}
	result, err := provider.Exec(ctx, machine.ID, []string{"sh", "-c", liveStepScript}, nil)
	if err != nil {
		return false, err
	}
	return result.ExitCode == 0, nil
}

func (p *orcaPool) reuseNamed(ctx context.Context, lane, ref string) (*poolClaim, error) {
	switch _, err := os.Lstat(p.dir.Orca(lane)); {
	case err == nil:
		return nil, fmt.Errorf("%s already has an Orca task under %s", lane, p.dir)
	case !errors.Is(err, fs.ErrNotExist):
		return nil, err
	}
	record, err := p.session.Recorded(lane)
	if errors.Is(err, workspace.ErrNotRecorded) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if record.Name != lane {
		return nil, fmt.Errorf("workspace record for %s names %s", lane, record.Name)
	}
	if record.Unverified || record.Machine == "" {
		p.session.Log.Warn("an incomplete workspace held under the claim name is removed and replaced", "lane", lane, "machine", record.Machine)
		if err := removeBrokenNamed(ctx, p.session, lane, record); err != nil {
			return nil, fmt.Errorf("replace incomplete workspace %s: %w", lane, err)
		}
		return nil, nil
	}
	machine, err := p.session.Provider.Get(ctx, record.Machine)
	switch {
	case errors.Is(err, providers.ErrNotFound):
		p.session.Log.Warn("a workspace held under the claim name has no machine at the provider, so its record is removed and replaced", "lane", lane, "machine", record.Machine)
		if err := removeBrokenNamed(ctx, p.session, lane, record); err != nil {
			return nil, fmt.Errorf("replace missing workspace %s: %w", lane, err)
		}
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("observe workspace %s before reusing it: %w", lane, err)
	case machine.ID != record.Machine || machine.Provider != record.Provider || machine.Labels[workspace.LabelWorkspace] != lane:
		return nil, fmt.Errorf("%s machine %s does not carry the ownership of workspace %s", record.Provider, record.Machine, lane)
	}
	live, err := hasLiveStep(ctx, p.session.Provider, machine)
	if err != nil {
		return nil, err
	}
	if live {
		return &poolClaim{Workspace: record.Name, Machine: record.Machine, Allocation: allocationCreated, Replenish: p.replenish()}, nil
	}
	result, err := p.session.Reuse(ctx, lane, workspace.Source{Ref: ref})
	if err != nil {
		if !unusableReuse(ctx, err) {
			return nil, err
		}
		p.session.Log.Warn("an existing workspace held under the claim name is unusable, so it is destroyed and replaced", "lane", lane, "machine", record.Machine, "failure", failureOf(err).describe())
		if destroyErr := removeBrokenNamed(ctx, p.session, lane, record); destroyErr != nil {
			return nil, fmt.Errorf("replace unusable workspace %s: %w", lane, errors.Join(err, destroyErr))
		}
		return nil, nil
	}
	return &poolClaim{Workspace: result.Name, Machine: result.Machine, Allocation: allocationCreated, Replenish: p.replenish()}, nil
}

func removeBrokenNamed(ctx context.Context, session *workspace.Session, name string, record *workspace.Record) error {
	destroyCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), failedStopWithin)
	defer cancel()
	if record.Machine == "" {
		return cleanupUnassigned(destroyCtx, session, name, record)
	}
	err := session.Destroy(destroyCtx, name)
	if errors.Is(err, workspace.ErrNotRecorded) {
		return nil
	}
	return err
}

func cleanupUnassigned(ctx context.Context, session *workspace.Session, name string, record *workspace.Record) error {
	machines, err := session.Provider.List(ctx, map[string]string{workspace.LabelWorkspace: name})
	if err != nil {
		return err
	}
	for _, machine := range machines {
		if machine.Provider != record.Provider || machine.Labels[workspace.LabelWorkspace] != name {
			continue
		}
		if err := session.Provider.Destroy(ctx, machine.ID); err != nil && !errors.Is(err, providers.ErrNotFound) {
			return err
		}
		if _, err := session.Provider.Get(ctx, machine.ID); !errors.Is(err, providers.ErrNotFound) {
			return fmt.Errorf("%s is still at the provider after its destroy: %w", machine.ID, err)
		}
	}
	held, err := session.State.Hold(name)
	if err != nil {
		return err
	}
	err = errors.Join(state.Remove(session.State.Workspace(name)), state.Remove(session.State.SSH(name)))
	held.Release()
	if err != nil {
		return err
	}
	err = session.Destroy(ctx, name)
	if errors.Is(err, workspace.ErrNotRecorded) {
		return nil
	}
	return err
}
