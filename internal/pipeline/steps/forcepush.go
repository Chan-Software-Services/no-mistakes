package steps

import (
	"fmt"
	"slices"
	"strings"

	"github.com/kunchenguid/no-mistakes/internal/git"
)

// gitRunner runs a git subcommand and returns trimmed stdout. Callers bind it
// to the right working directory and environment (git.Run for the push step,
// stepGitRun for the CI step so test env overrides apply).
type gitRunner func(args ...string) (string, error)

// forcePushDecision describes how to push a head to a remote branch safely.
// Exactly one of newBranch / upToDate / fastForward is true, or none (a guarded
// force-push anchored to remoteSHA is required).
type forcePushDecision struct {
	remoteSHA string // current remote head; the lease anchor for a force-push
	newBranch bool   // the branch does not exist on the remote -> plain push
	upToDate  bool   // the remote already points at the head -> no push needed
	// fastForward means the remote head is already an ancestor of the head
	// being pushed, so the update only appends: nothing on the remote can be
	// discarded and no force is needed. Force-with-lease would also succeed
	// here; a plain push is preferred because it is the remote, not our own
	// lease bookkeeping, that then enforces the no-rewrite property - which is
	// what an open PR's head, and a review attestation bound to an exact SHA,
	// actually depend on.
	fastForward bool
}

// forcePushWouldDiscardError reports that a force-push would discard commits
// present on the remote branch that the pipeline never incorporated. Refusing
// is the whole point: it is what keeps an out-of-band push from being silently
// dropped by a publication that never saw it.
type forcePushWouldDiscardError struct {
	ref       string
	remoteSHA string
	dropped   []string
}

func (e *forcePushWouldDiscardError) Error() string {
	sample := e.dropped
	if len(sample) > 5 {
		sample = sample[:5]
	}
	return fmt.Sprintf(
		"refusing to force-push %s: remote head %s carries %d commit(s) the pipeline never incorporated (e.g. %s); pushing would discard upstream work. Fetch the current remote branch, merge it into your branch, and push again, or push manually if this overwrite is intended.",
		e.ref, shortSHA(e.remoteSHA), len(e.dropped), strings.Join(shortSHAs(sample), ", "),
	)
}

// resolveForcePushDecision re-reads the current state of ref on the push remote
// and decides whether force-pushing newHeadSHA would discard commits the
// pipeline never incorporated. It returns a decision the caller acts on, or a non-nil
// error when the push must NOT proceed (either git failed, in which case we
// fail safe rather than degrade to a blind --force, or the push would discard
// such commits).
//
// lastPublishedSHA is the head the pipeline last published to this branch: this
// run's recorded pushed head, else a prior run's, else "". It is never a head
// the pipeline has only fetched.
//
// When the remote still points there, the push replaces only what the pipeline
// itself published. Otherwise, or when nothing is recorded, the push is allowed
// only when every commit now on the remote is already incorporated, by content
// (patch-id, in a commit beyond the run's base or the base branch), into
// newHeadSHA, or is part of the history the run already knew (reachable from
// baseSHA or from one of operatorSubmitted) and is thus a deliberate rewrite
// rather than a clobber. Anything else is refused rather than discarded. baseTip
// names the base branch's tip as this run's Rebase step fetched it; "" leaves
// that tip out of the patch-id match.
func resolveForcePushDecision(gitRun gitRunner, pushURL, ref, newHeadSHA, lastPublishedSHA, baseSHA, baseTip string, operatorSubmitted ...string) (forcePushDecision, error) {
	current, err := lsRemoteSHA(gitRun, pushURL, ref)
	if err != nil {
		return forcePushDecision{}, fmt.Errorf("resolve remote head for %s: %w", ref, err)
	}
	if current == "" {
		return forcePushDecision{newBranch: true}, nil
	}
	if current == newHeadSHA {
		return forcePushDecision{remoteSHA: current, upToDate: true}, nil
	}
	// A fast-forward discards nothing by construction, so it needs neither the
	// lease nor --force. The ancestry test is local: when the remote head is a
	// commit we do not have (it arrived out of band), git errors and we fall
	// through to the guarded path below, which fetches it properly.
	if _, err := gitRun("merge-base", "--is-ancestor", current, newHeadSHA); err == nil {
		return forcePushDecision{remoteSHA: current, fastForward: true}, nil
	}
	if lastPublishedSHA != "" && current == lastPublishedSHA {
		// Remote still at what the pipeline last published: the force-push only
		// rewrites what it put there itself.
		return forcePushDecision{remoteSHA: current}, nil
	}
	// The remote is not at a recorded publication. Allow the push only if
	// everything now on the remote is already represented in what we are about
	// to push (or in the history the run is knowingly rewriting); otherwise
	// refuse rather than discard it.
	known := append([]string{baseSHA}, operatorSubmitted...)
	dropped, err := remoteCommitsNotIncorporated(gitRun, pushURL, ref, newHeadSHA, current, baseTip, known)
	if err != nil {
		return forcePushDecision{}, fmt.Errorf("verify force-push safety for %s: %w", ref, err)
	}
	if len(dropped) == 0 {
		return forcePushDecision{remoteSHA: current}, nil
	}
	return forcePushDecision{}, &forcePushWouldDiscardError{ref: ref, remoteSHA: current, dropped: dropped}
}

// lsRemoteSHA returns the SHA a ref resolves to on a remote, or "" when the ref
// does not exist there.
func lsRemoteSHA(gitRun gitRunner, remote, ref string) (string, error) {
	out, err := gitRun("ls-remote", remote, ref)
	if err != nil {
		return "", err
	}
	fields := strings.Fields(strings.TrimSpace(out))
	if len(fields) == 0 {
		return "", nil
	}
	return fields[0], nil
}

// remoteCommitsNotIncorporated returns the commits reachable from remoteSHA
// that are not reachable from newHeadSHA or from any of the known commits, and
// whose changes newHeadSHA does not carry (by patch-id, in a commit beyond the
// known ones or baseTip). It first fetches the remote branch tip into FETCH_HEAD
// so the commits are available locally for the comparison, without disturbing
// remote-tracking refs.
//
// Using --cherry-pick (patch-id equivalence) rather than a plain ancestry check
// is what makes this correct across an operator's own rebase: a clean rebase
// rewrites commit SHAs but preserves patch-ids, so replayed commits are
// recognized as incorporated, while a commit that only ever existed on the
// remote is reported as about-to-be-discarded.
//
// Excluding the ancestors of the known commits (the run's base, and earlier
// submissions of the operator's own) is what lets a force push legitimately
// rewrite history the gate already knew - the common amend, or reverting the
// pipeline's own prior autofix commit - without flagging it as data loss, while
// still catching a commit that reached the branch out of band. A known commit is
// omitted when empty/zero or not resolvable locally, which only makes the check
// stricter (more likely to refuse), never laxer.
//
// That exclusion also hides, from the patch-id comparison, the head's own copy
// of a commit that a known commit reaches. So a commit the walk lists is still
// carried when replayedCommits finds it.
func remoteCommitsNotIncorporated(gitRun gitRunner, pushURL, ref, newHeadSHA, remoteSHA, baseTip string, known []string) ([]string, error) {
	branch := strings.TrimPrefix(ref, "refs/heads/")
	if _, err := gitRun("fetch", "--no-tags", pushURL, "refs/heads/"+branch); err != nil {
		return nil, fmt.Errorf("fetch remote branch: %w", err)
	}
	args := []string{"rev-list", "--cherry-pick", "--right-only", newHeadSHA + "..." + remoteSHA}
	for _, sha := range known {
		if sha == "" || git.IsZeroSHA(sha) {
			continue
		}
		if _, err := gitRun("rev-parse", "--verify", "--quiet", sha+"^{commit}"); err == nil {
			args = append(args, "^"+sha)
		}
	}
	out, err := gitRun(args...)
	if err != nil {
		return nil, err
	}
	var commits []string
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			commits = append(commits, line)
		}
	}
	if len(commits) == 0 {
		return nil, nil
	}
	replayed := replayedCommits(gitRun, newHeadSHA, remoteSHA, baseTip)
	return slices.DeleteFunc(commits, func(sha string) bool { return replayed[sha] }), nil
}

// replayedCommits returns the commits of remoteSHA whose patch a commit of
// newHeadSHA beyond baseTip repeats. Only a commit git marks as equal counts:
// one the walk leaves out says nothing, since baseTip can be remoteSHA itself.
// Without a readable baseTip it returns none.
func replayedCommits(gitRun gitRunner, newHeadSHA, remoteSHA, baseTip string) map[string]bool {
	if baseTip == "" {
		return nil
	}
	out, err := gitRun("rev-list", "--cherry-mark", "--right-only", newHeadSHA+"..."+remoteSHA, "^"+baseTip)
	if err != nil {
		return nil
	}
	replayed := map[string]bool{}
	for _, line := range strings.Fields(out) {
		if sha, equal := strings.CutPrefix(line, "="); equal {
			replayed[sha] = true
		}
	}
	return replayed
}

func shortSHAs(shas []string) []string {
	out := make([]string, len(shas))
	for i, s := range shas {
		out[i] = shortSHA(s)
	}
	return out
}
