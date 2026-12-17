package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/spf13/cobra"

	"github.com/yasyf/cc-remote/internal/providers"
	"github.com/yasyf/cc-remote/internal/state"
	"github.com/yasyf/cc-remote/internal/workspace"
)

var ErrClaimUncertain = errors.New("claim allocation is uncertain")

type UncertainClaimError struct {
	Workspace string
	Provider  string
	Machine   string
}

func (e *UncertainClaimError) Error() string {
	if e.Machine != "" {
		return fmt.Sprintf("%s: %s workspace %s has an unverified create record for machine %s, which was not found at the provider; keeping its record instead of allocating again", ErrClaimUncertain.Error(), e.Provider, e.Workspace, e.Machine)
	}
	return fmt.Sprintf("%s: %s workspace %s has an unverified create record with no machine ID and no labelled machine at the provider; keeping its record instead of allocating again", ErrClaimUncertain.Error(), e.Provider, e.Workspace)
}

func (e *UncertainClaimError) Unwrap() error {
	return ErrClaimUncertain
}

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
runtime, task or worker. If a healthy workspace is already held under the lane's name, claim reuses it and
returns the same output (a repeat claim is for a caller whose earlier claim started no step yet); if a
leftover under that name is confirmed incomplete or unusable, claim removes and replaces it, while transient
reuse errors leave the workspace untouched. With no warm workspace ready it creates a workspace named after
the lane. Either way it starts a detached orca pool fill to top the pool back up, and prints the workspace,
its machine, and whether it was warm or created. The caller runs its commands with step and ends with
destroy, after which the next fill reaps the record.`,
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
	if member != nil {
		defer release()
		var result *workspace.Result
		err := pool.startTTL(ctx, member.Name)
		if err == nil {
			result, err = session.Reuse(ctx, member.Name, workspace.Source{Ref: ref})
		}
		if err == nil {
			err = pool.settle(member, nil, nil)
		}
		if err != nil {
			return poolClaim{}, errors.Join(err, pool.releaseClaimedMember(ctx, member, lane, err))
		}
		return poolClaim{Workspace: member.Name, Machine: result.Machine, Allocation: allocationWarm, Replenish: pool.replenish()}, nil
	}
	result, err := session.Create(ctx, lane, workspace.Source{Ref: ref})
	if err != nil {
		return poolClaim{}, err
	}
	return poolClaim{Workspace: result.Name, Machine: result.Machine, Allocation: allocationCreated, Replenish: pool.replenish()}, nil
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
	reason, err := p.refusal(ctx, member)
	if err != nil {
		return nil, err
	}
	if reason != "" {
		return nil, p.releaseBrokenMember(ctx, member, reason, nil)
	}
	var result *workspace.Result
	err = p.startTTL(ctx, member.Name)
	if err == nil {
		result, err = p.session.Reuse(ctx, member.Name, workspace.Source{Ref: ref})
	}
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

func (p *orcaPool) releaseClaimedMember(ctx context.Context, member *orcaMember, lane string, cause error) error {
	reason := "its claim failed before it was ready"
	if errors.Is(ctx.Err(), context.Canceled) || errors.Is(cause, context.Canceled) {
		reason = "its claim was canceled before it was ready"
	}
	return p.releaseMember(ctx, member.Name, reason, cause, func(m *orcaMember) bool {
		return p.ownsFreshClaim(m, lane)
	}, true)
}

func (p *orcaPool) releaseBrokenMember(ctx context.Context, member *orcaMember, reason string, cause error) error {
	return p.releaseMember(ctx, member.Name, reason, cause, func(m *orcaMember) bool {
		return m.Lane == member.Lane && (m.State == memberClaimed || m.State == memberPrepared)
	}, false)
}

func (p *orcaPool) ownsFreshClaim(member *orcaMember, lane string) bool {
	return member != nil &&
		member.Lane == lane &&
		member.Provider == p.session.Kind &&
		member.Profile == p.session.Profile &&
		member.Key == p.key &&
		member.State == memberClaimed
}

func (p *orcaPool) releaseMember(ctx context.Context, name, reason string, cause error, eligible func(*orcaMember) bool, reportDestroy bool) error {
	switch _, err := os.Lstat(p.dir.Orca(name)); {
	case err == nil:
		return nil
	case !errors.Is(err, fs.ErrNotExist):
		return err
	}
	current, err := p.load(name)
	if err != nil || current == nil || !eligible(current) {
		return err
	}
	destroyCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), failedStopWithin)
	defer cancel()
	record, recErr := p.session.Recorded(name)
	switch {
	case errors.Is(recErr, workspace.ErrNotRecorded):
		marked, err := p.markMemberIf(name, eligible, memberReleased, reason, cause)
		if err != nil || !marked {
			return err
		}
		if err := p.session.Destroy(destroyCtx, name); err != nil && !errors.Is(err, workspace.ErrNotRecorded) {
			p.session.Log.Warn("removing a warm workspace record failed", "workspace", name, "failure", failureOf(err).describe())
			if reportDestroy {
				return fmt.Errorf("release warm workspace %s: %w", name, err)
			}
		}
		return nil
	case recErr != nil || record.Name != name:
		_, err := p.markMemberIf(name, eligible, memberStopped, reason, cause)
		return err
	case record.Machine == "":
		marked, err := p.markMemberIf(name, eligible, memberReleased, reason, cause)
		if err != nil || !marked {
			return err
		}
		if err := cleanupUnassigned(destroyCtx, p.session, name, record); err != nil {
			p.session.Log.Warn("removing an incomplete warm workspace failed", "workspace", name, "failure", failureOf(err).describe())
			_, stopErr := p.markMemberIf(name, func(m *orcaMember) bool {
				return m.Lane == current.Lane && m.State == memberReleased
			}, memberStopped, reason, cause)
			if reportDestroy {
				return errors.Join(fmt.Errorf("release incomplete warm workspace %s: %w", name, err), stopErr)
			}
			return stopErr
		}
		return nil
	default:
		owned, err := ownedMachine(destroyCtx, p.session.Provider, record, name, current.Key)
		switch {
		case err != nil:
			p.session.Log.Warn("leaving a warm workspace untouched because its machine ownership lookup failed", "workspace", name, "machine", record.Machine, "failure", failureOf(err).describe())
			marked, markErr := p.markMemberIf(name, eligible, memberReleased, reason, cause)
			if markErr != nil {
				return errors.Join(fmt.Errorf("confirm ownership of warm workspace %s before releasing it: %w", name, err), markErr)
			}
			if !marked {
				return nil
			}
			return fmt.Errorf("confirm ownership of warm workspace %s before releasing it: %w", name, err)
		case !owned:
			p.session.Log.Warn("leaving a warm workspace untouched because its machine ownership was not confirmed", "workspace", name, "machine", record.Machine)
			_, err := p.markMemberIf(name, eligible, memberStopped, reason, cause)
			return err
		}
		marked, err := p.markMemberIf(name, eligible, memberReleased, reason, cause)
		if err != nil || !marked {
			return err
		}
		if err := p.session.Destroy(destroyCtx, name); err != nil && !errors.Is(err, workspace.ErrNotRecorded) {
			p.session.Log.Warn("destroying a warm workspace failed, so the next fill reaps it", "workspace", name, "failure", failureOf(err).describe())
			if reportDestroy {
				return fmt.Errorf("release warm workspace %s: %w", name, err)
			}
		}
		return nil
	}
}

func (p *orcaPool) markMemberIf(name string, allow func(*orcaMember) bool, next memberState, reason string, cause error) (bool, error) {
	marked := false
	err := p.locked(func() error {
		member, err := p.load(name)
		if err != nil || member == nil || !allow(member) {
			return err
		}
		member.State, member.Reason = next, reason
		if cause != nil {
			member.Failure = failureOf(cause)
		}
		if err := p.save(member); err != nil {
			return err
		}
		marked = true
		return nil
	})
	return marked, err
}

func ownedMachine(ctx context.Context, provider providers.Provider, record *workspace.Record, name, poolKey string) (bool, error) {
	machine, err := provider.Get(ctx, record.Machine)
	if err != nil {
		if errors.Is(err, providers.ErrNotFound) {
			return true, nil
		}
		return false, err
	}
	if machine.ID != record.Machine || machine.Provider != record.Provider || machine.Labels[workspace.LabelWorkspace] != name {
		return false, nil
	}
	return poolKey == "" || machine.Labels[workspace.LabelPool] == poolKey, nil
}

func unusableReuse(ctx context.Context, err error) bool {
	if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return false
	}
	return errors.Is(err, workspace.ErrNotRecorded) || errors.Is(err, workspace.ErrUnverified) || errors.Is(err, workspace.ErrStale) || errors.Is(err, providers.ErrNotFound)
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
		return nil, p.recoverUnverifiedNamed(ctx, lane, record)
	}
	machine, err := p.session.Provider.Get(ctx, record.Machine)
	switch {
	case errors.Is(err, providers.ErrNotFound):
		p.session.Log.Warn("a workspace held under the claim name has no machine at the provider, so its record is removed and replaced", "lane", lane, "machine", record.Machine)
		if err := removeBrokenNamed(ctx, p.session, lane); err != nil {
			return nil, fmt.Errorf("replace missing workspace %s: %w", lane, err)
		}
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("observe workspace %s before reusing it: %w", lane, err)
	case machine.ID != record.Machine || machine.Provider != record.Provider || machine.Labels[workspace.LabelWorkspace] != lane:
		return nil, fmt.Errorf("%s machine %s does not carry the ownership of workspace %s", record.Provider, record.Machine, lane)
	}
	result, err := p.session.Reuse(ctx, lane, workspace.Source{Ref: ref})
	if err != nil {
		if !unusableReuse(ctx, err) {
			return nil, err
		}
		p.session.Log.Warn("an existing workspace held under the claim name is unusable, so it is destroyed and replaced", "lane", lane, "machine", record.Machine, "failure", failureOf(err).describe())
		if destroyErr := removeBrokenNamed(ctx, p.session, lane); destroyErr != nil {
			return nil, fmt.Errorf("replace unusable workspace %s: %w", lane, errors.Join(err, destroyErr))
		}
		return nil, nil
	}
	return &poolClaim{Workspace: result.Name, Machine: result.Machine, Allocation: allocationCreated, Replenish: p.replenish()}, nil
}

func (p *orcaPool) recoverUnverifiedNamed(ctx context.Context, lane string, record *workspace.Record) error {
	if record.Machine == "" {
		machines, err := p.session.Provider.List(ctx, map[string]string{workspace.LabelWorkspace: lane})
		if err != nil {
			return fmt.Errorf("observe incomplete workspace %s: %w", lane, err)
		}
		matched := matchingWorkspaceMachines(machines, record.Provider, lane)
		if len(matched) == 0 {
			p.session.Log.Warn("leaving an unverified workspace record in place because the provider read confirmed no machine", "lane", lane, "provider", record.Provider)
			return &UncertainClaimError{Workspace: lane, Provider: record.Provider}
		}
		p.session.Log.Warn("an incomplete workspace held under the claim name is removed and replaced", "lane", lane, "machine", record.Machine)
		destroyCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), failedStopWithin)
		defer cancel()
		if err := destroyUnassigned(destroyCtx, p.session, lane, matched); err != nil {
			return fmt.Errorf("replace incomplete workspace %s: %w", lane, err)
		}
		return nil
	}
	machine, err := p.session.Provider.Get(ctx, record.Machine)
	switch {
	case errors.Is(err, providers.ErrNotFound):
		p.session.Log.Warn("leaving an unverified workspace record in place because its machine was not found at the provider", "lane", lane, "provider", record.Provider, "machine", record.Machine)
		return &UncertainClaimError{Workspace: lane, Provider: record.Provider, Machine: record.Machine}
	case err != nil:
		return fmt.Errorf("observe incomplete workspace %s: %w", lane, err)
	case machine.ID != record.Machine || machine.Provider != record.Provider || machine.Labels[workspace.LabelWorkspace] != lane:
		return fmt.Errorf("%s machine %s does not carry the ownership of workspace %s", record.Provider, record.Machine, lane)
	}
	p.session.Log.Warn("an incomplete workspace held under the claim name is removed and replaced", "lane", lane, "machine", record.Machine)
	if err := removeBrokenNamed(ctx, p.session, lane); err != nil {
		return fmt.Errorf("replace incomplete workspace %s: %w", lane, err)
	}
	return nil
}

func removeBrokenNamed(ctx context.Context, session *workspace.Session, name string) error {
	destroyCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), failedStopWithin)
	defer cancel()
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
	return destroyUnassigned(ctx, session, name, matchingWorkspaceMachines(machines, record.Provider, name))
}

func matchingWorkspaceMachines(machines []providers.Machine, provider, name string) []providers.Machine {
	var matched []providers.Machine
	for _, machine := range machines {
		if machine.Provider == provider && machine.Labels[workspace.LabelWorkspace] == name {
			matched = append(matched, machine)
		}
	}
	return matched
}

func destroyUnassigned(ctx context.Context, session *workspace.Session, name string, machines []providers.Machine) error {
	for _, machine := range machines {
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
