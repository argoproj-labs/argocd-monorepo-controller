package git

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"

	utilexec "github.com/argoproj/argo-cd/v3/util/exec"
)

// WithListRevisionsCache sets list revisions cacher
func WithListRevisionsCache(cache listRevisionsCache) ClientOpts {
	return func(c *nativeGitClient) {
		c.listRevisionsCache = cache
		c.useListRevisionsCache = true
	}
}

// WithListRevisionsCache sets list revisions cacher
func WithDiffTreeCache(cache diffTreeCache) ClientOpts {
	return func(c *nativeGitClient) {
		c.diffTreeCache = cache
		c.useDiffTreeCache = true
	}
}

type listRevisionsCache interface {
	GetListRevisions(repoURL, previousRevision, targetRevision string) ([]string, error)
	SetListRevisions(repoURL, previousRevision, targetRevision string, revisions []string) error
}

type diffTreeCache interface {
	GetDiffTree(repoURL, revision string) ([]string, error)
	SetDiffTree(repoURL, revision string, files []string) error
}

func (m *nativeGitClient) ListRevisions(revision string, targetRevision string, useCache bool) ([]string, error) {
	cached := false
	var err error
	if revision == "" {
		return []string{targetRevision}, nil
	}

	if !IsCommitSHA(revision) || !IsCommitSHA(targetRevision) {
		err = errors.New("invalid revision provided, must be SHA")
		return nil, err
	}

	if m.OnRevList != nil {
		done := m.OnRevList(m.repoURL)
		defer func() {
			done(cached, err == nil)
		}()
	}
	if revision == targetRevision {
		return []string{revision}, nil
	}

	var revisions []string
	// Try to get from cache first
	if useCache && m.useListRevisionsCache && m.listRevisionsCache != nil {
		if revisions, err = m.listRevisionsCache.GetListRevisions(m.repoURL, revision, targetRevision); err == nil {
			cached = true
			return revisions, nil
		}
	}

	var out string
	out, err = m.runCmd("rev-list", "--ancestry-path", fmt.Sprintf("%s..%s", revision, targetRevision))
	if err != nil {
		return nil, err
	}

	if out == "" {
		revisions = []string{}
	} else {
		revisions = strings.Split(out, "\n")
	}

	// Cache successful results with non-zero length
	if useCache && err == nil && len(revisions) > 0 && m.useListRevisionsCache && m.listRevisionsCache != nil {
		_ = m.listRevisionsCache.SetListRevisions(m.repoURL, revision, targetRevision, revisions)
	}

	return revisions, nil
}

func (m *nativeGitClient) DiffTree(targetRevision string) ([]string, error) {
	cached := false
	var err error

	if !IsCommitSHA(targetRevision) {
		return []string{}, errors.New("invalid revision provided, must be SHA")
	}
	if m.OnDiffTree != nil {
		done := m.OnDiffTree(m.repoURL)
		defer func() {
			done(cached, err == nil)
		}()
	}

	var result []string
	if m.useDiffTreeCache && m.diffTreeCache != nil {
		if result, err = m.diffTreeCache.GetDiffTree(m.repoURL, targetRevision); err == nil {
			cached = true
			return result, nil
		}
	}

	var out string
	out, err = m.runCmd("diff-tree", "--no-commit-id", "--name-only", "-m", "-r", "-z", targetRevision)
	if err != nil {
		return nil, fmt.Errorf("failed to diff %s: %w", targetRevision, err)
	}

	if out == "" {
		return []string{}, nil
	}
	out = strings.TrimSuffix(out, "\x00")
	files := strings.Split(out, "\x00")

	// Cache successful results with non-zero length
	if err == nil && len(files) > 0 && m.useDiffTreeCache && m.diffTreeCache != nil {
		_ = m.diffTreeCache.SetDiffTree(m.repoURL, targetRevision, files)
	}
	return files, nil
}

// FirstDiffTree returns the first of the given revisions, in the order they
// are given, whose changed files the filter accepts, and an empty revision
// when the filter accepts none of them.
//
// The changed files of the revisions are read from a single
// `git diff-tree --stdin` run whose output is consumed as it arrives, so a
// walk of any length costs one git process, and the run is stopped as soon as
// the filter accepts a revision. git is therefore only left to read as far
// past the answer as the output it has already written into the pipe, which
// is nothing at all while the walk keeps up with it.
//
// git reports no changed files for a root commit, and for
// a commit at the boundary of a shallow history, whose parents are missing
// locally. Such a revision is never the answer, and the filter is not called
// for it. Note that git also reports no changed files for a revision that is
// missing from the local repository altogether: unlike DiffTree, which fails
// on one, `git diff-tree --stdin` passes over it without a word, so the
// revisions have to be ones the local repository holds.
func (m *nativeGitClient) FirstDiffTree(revisions []string, filter func(files []string) bool) (string, error) {
	for _, revision := range revisions {
		if !IsCommitSHA(revision) {
			return "", errors.New("invalid revision provided, must be SHA")
		}
	}

	cached := true
	var err error
	if m.OnDiffTree != nil {
		done := m.OnDiffTree(m.repoURL)
		defer func() {
			done(cached, err == nil)
		}()
	}

	// The cache answers the walk as far as it holds it. The revisions below
	// the first one it misses are all read from the git run, including the
	// ones the cache happens to hold: the run reads them in the order they
	// are given, and a tree diff it has the objects open for costs less than
	// a round trip to the cache.
	for i, revision := range revisions {
		files, hit := m.cachedDiffTree(revision)
		if !hit {
			cached = false
			var answer string
			answer, err = m.firstDiffTreeFromGit(revisions[i:], filter)
			return answer, err
		}
		if len(files) > 0 && filter(files) {
			return revision, nil
		}
	}
	return "", nil
}

// firstDiffTreeFromGit answers FirstDiffTree from a single
// `git diff-tree --stdin` run over the given revisions, of which there is at
// least one. The changed files it reads are written to the cache, and the run
// is stopped as soon as the filter accepts a revision.
func (m *nativeGitClient) firstDiffTreeFromGit(revisions []string, filter func(files []string) bool) (string, error) {
	var ctx context.Context
	// A run the walk leaves before its end is killed, and the context also
	// bounds one that does not finish in time on its own.
	execTimeout := utilexec.GetExecTimeout()
	if execTimeout != time.Duration(0) {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), execTimeout)
		defer cancel()
	} else {
		ctx = context.Background()
	}

	// -z terminates every path with a NUL instead of quoting the paths that
	// hold an unusual character, and the %x00 of the format puts an empty
	// record in front of the hash of every commit. A commit header is told
	// apart from a path by that marker rather than by its shape, which a path
	// could imitate: a path may hold anything but a NUL.
	cmd := exec.CommandContext(ctx, "git", "diff-tree", "--name-only", "-r", "-z", "-m", "--format=%x00%H", "--stdin")
	cmd.Stdin = strings.NewReader(strings.Join(revisions, "\n") + "\n")
	// The revisions are fed to the run by a goroutine of the os/exec package,
	// which a run that is killed before it has read them all leaves blocked
	// on a write until the kill reaches it. WaitDelay keeps Wait from waiting
	// on that goroutine indefinitely.
	cmd.WaitDelay = time.Minute
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	m.prepareCmd(cmd)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", fmt.Errorf("failed to open the output of %v: %w", cmd.Args, err)
	}
	start := time.Now()
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("failed to start %v: %w", cmd.Args, err)
	}

	var (
		answer string
		files  = make(map[string][]string)
	)
	readComplete, readErr := readDiffTrees(bufio.NewReader(stdout), func(revision string, changed []string) bool {
		if revision == "" || len(changed) == 0 {
			return true
		}
		if m.useDiffTreeCache {
			// current, ok := files[revision]
			// if ok {
			// 	current = append(current, changed...)
			// 	files[revision] = current
			// } else {
			files[revision] = changed
			//}
		}
		if filter(changed) {
			answer = revision
			return false
		}
		return true
	})

	// The run is killed when the walk left it before its end, so that it does
	// not go on reading revisions whose answer is no longer wanted. The pipe
	// is drained either way: it holds whatever git wrote into it before it
	// was killed, and Wait cannot return while a write of git is blocked on a
	// pipe nobody reads.
	stopped := answer != "" || readErr != nil
	if stopped {
		_ = cmd.Process.Kill()
	}
	_, _ = io.Copy(io.Discard, stdout)
	waitErr := cmd.Wait()
	log.WithFields(log.Fields{
		"dir":          cmd.Dir,
		"revisions":    len(revisions),
		"cacheEntries": len(files),
		"stopped":      stopped,
		"readComplete": readComplete,
		"duration":     time.Since(start),
	}).Debugf("%v", cmd.Args)

	if readErr != nil {
		return "", fmt.Errorf("failed to read the changed files of the %d revisions below %s: %w", len(revisions), revisions[0], readErr)
	}
	if waitErr != nil && !readComplete {
		if !stopped && ctx.Err() != nil {
			return "", fmt.Errorf("error after %v diffing the %d revisions below %s: %w", time.Since(start), len(revisions), revisions[0], ctx.Err())
		}
		return "", fmt.Errorf("failed to diff the %d revisions below %s: %w: %s", len(revisions), revisions[0], waitErr, strings.TrimSpace(stderr.String()))
	}
	m.cacheDiffTrees(files)
	return answer, nil
}

// readDiffTrees reads the commits of the output of `git diff-tree --stdin`,
// which arrive in the order the revisions were given, and hands each of them
// to visit together with the files it changed. It stops when visit reports
// that no further commit is wanted.
//
// visit() returns true as long as no answer was found and iterations need to continue
//
// The records are like following, without new line separators, ^@ is a zero byte:
// ^@SHA^@    # empty, only produced when --always specified
// ^@SHA^@\npath/filename^@
// ^@SHA^@\npath/filename1^@path/filename2^@
//
// When there are changes from both parents, there we expect two entries in sequence
// with the same SHA
//
// The function return error if a non-EOF was encountered while
// reading The boolean return value is true when the scanning was
// complete and answer was found (visit() returned true)
func readDiffTrees(out *bufio.Reader, visit func(revision string, files []string) bool) (bool, error) {
	var (
		revision  string
		lastrev   string
		files     []string
		wantHash  bool // signal to read revision
		firstPath bool // signal to read first path
	)
	for {
		atEOF := false
		record, err := out.ReadString(0)
		if err != nil {
			atEOF = errors.Is(err, io.EOF)
			if !atEOF {
				return false, err
			}
		}
		record = strings.TrimSuffix(record, "\x00")

		switch {
		case atEOF:
			// The output ends with the NUL that terminates the last path of
			// the last commit, which closes the commit that was being read.
			return visit(revision, files), nil
		case record == "":
			lastrev = revision
			revision = ""
			wantHash = true
		case wantHash:
			revision, wantHash, firstPath = record, false, true
			if lastrev != revision {
				// SHA changes - we concatenates files
				// from all the entries with the same SHA
				if !visit(lastrev, files) {
					return true, nil
				}
				files = nil
			}

		case revision != "":
			if firstPath {
				// The newline that ends the header line of the commit is
				// carried at the front of the first path of its diff.
				record = strings.TrimPrefix(record, "\n")
				firstPath = false
				if record == "" {
					continue
				}
			}
			files = append(files, record)
		}
	}
}

// cachedDiffTree returns the changed files the cache holds for the revision,
// and reports whether it holds them at all.
func (m *nativeGitClient) cachedDiffTree(revision string) ([]string, bool) {
	if !m.useDiffTreeCache || m.diffTreeCache == nil {
		return nil, false
	}
	files, err := m.diffTreeCache.GetDiffTree(m.repoURL, revision)
	if err != nil {
		return nil, false
	}
	return files, true
}

// cacheDiffTrees writes the changed files of the given revisions to the cache.
//
// A revision that changed no file is deliberately never cached: git also
// reports no changed files for a commit whose parents are missing from a
// shallow history, so an empty result is not a property of the commit but of
// how much of the history happens to be on disk, and caching it would outlive
// the fetch that fills the gap.
func (m *nativeGitClient) cacheDiffTrees(changed map[string][]string) {
	if !m.useDiffTreeCache || m.diffTreeCache == nil {
		return
	}
	for revision, files := range changed {
		if len(files) > 0 {
			_ = m.diffTreeCache.SetDiffTree(m.repoURL, revision, files)
		}
	}
}

// IsShallow reports whether the local repository holds a truncated history.
func (m *nativeGitClient) IsShallow() (bool, error) {
	out, err := m.runCmd("rev-parse", "--is-shallow-repository")
	if err != nil {
		return false, fmt.Errorf("failed to check whether the repository is shallow: %w", err)
	}
	return strings.TrimSpace(out) == "true", nil
}

// HasCommits reports whether the local repository holds any commit. It tells a
// freshly initialized repository, which is not shallow only because it has no
// history at all, from one that has already been fetched.
func (m *nativeGitClient) HasCommits() (bool, error) {
	out, err := m.runCmd("rev-list", "-n", "1", "--all")
	if err != nil {
		return false, fmt.Errorf("failed to list the commits of the repository: %w", err)
	}
	return strings.TrimSpace(out) != "", nil
}

// ShallowBoundaries returns the grafted commits at the bottom of a shallow
// history. Their parents are not available locally, so `git diff-tree` reports
// no changed files for them, and they must never be taken for commits that
// changed nothing.
//
// a .shallow file entry is just a line with commit SHA
func (m *nativeGitClient) ShallowBoundaries() ([]string, error) {
	out, err := m.runCmd("rev-parse", "--git-path", "shallow")
	if err != nil {
		return nil, fmt.Errorf("failed to resolve the path of the shallow file: %w", err)
	}
	path := strings.TrimSpace(out)
	if !filepath.IsAbs(path) {
		path = filepath.Join(m.root, path)
	}
	content, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		// A repository that holds the full history has no shallow file.
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read the shallow file %s: %w", path, err)
	}
	var boundaries []string
	for line := range strings.SplitSeq(string(content), "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			boundaries = append(boundaries, trimmed)
		}
	}
	return boundaries, nil
}

// FetchShallow fetches the same refs as Fetch(""), truncating the history of
// every one of them to depth commits, counted from the tip of the ref. Tags
// are fetched as well, so that a revision only a tag points at becomes
// reachable as soon as the window is deep enough. A depth that reaches past
// the root of the history restores the repository to its complete state.
//
// Depth is absolute, and git shortens a window that is deeper than it,
// discarding history that earlier calls have paid for, so a window is
// extended by calling this again with a greater depth. git also offers
// --deepen to extend a window by a relative number of commits, but it leaves
// the history of a ref that has no boundary yet, a ref that was created since
// the last fetch, untruncated: such a ref arrives with its complete history,
// which is the very cost this is here to avoid.
func (m *nativeGitClient) FetchShallow(depth int) error {
	if depth <= 0 {
		return fmt.Errorf("fetch depth is %d, must be positive", depth)
	}
	return m.fetchWindow(fmt.Sprintf("--depth=%d", depth))
}

// Unshallow restores the full history of a repository that an incremental
// fetch has truncated. A plain fetch does not undo the truncation on its own.
func (m *nativeGitClient) Unshallow() error {
	return m.fetchWindow("--unshallow")
}

// fetchWindow runs the fetch of Fetch("") with an extra history argument. LFS
// objects are deliberately left out: the incremental change revision search
// reads commits and trees only, and never checks the work tree out.
func (m *nativeGitClient) fetchWindow(historyArg string) error {
	if m.OnFetch != nil {
		done := m.OnFetch(m.repoURL)
		defer done()
	}
	return m.runCredentialedCmd("fetch", "origin", historyArg, "--tags", "--force", "--prune")
}

// ListRevisionsFrom lists the commits of the history of revision, newest
// first, at most limit of them when limit is positive. In a shallow repository
// the walk stops at the boundary of the fetched window, so the result is the
// part of the history that is available locally.
//
// It also returns the depth of the listed history, the length of the longest
// ancestry path between the listed commits, which is the measure git counts
// the depth of a fetch in.
//
// The result is deliberately not cached: unlike the range of ListRevisions, it
// depends on how deep the local history happens to be.
func (m *nativeGitClient) ListRevisionsFrom(revision string, limit int) ([]string, int, error) {
	cached := false
	var err error

	if !IsCommitSHA(revision) {
		return nil, 0, errors.New("invalid revision provided, must be SHA")
	}
	if m.OnRevList != nil {
		done := m.OnRevList(m.repoURL)
		defer func() {
			done(cached, err == nil)
		}()
	}

	// --parents appends the parents of every commit to its line, which is
	// what the depth of the history is calculated from.
	args := []string{"rev-list", "--date-order", "--parents"}
	if limit > 0 {
		args = append(args, "-n", strconv.Itoa(limit))
	}
	args = append(args, revision)

	var out string
	out, err = m.runCmd(args...)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to list the revisions of %s: %w", revision, err)
	}
	if out == "" {
		return nil, 0, nil
	}
	revisions, depth := revisionsWithDepth(strings.Split(out, "\n"))
	return revisions, depth, nil
}

// ListRevisionsAll lists all the commits newest first, at most limit
// of them when limit is positive. In a shallow repository the walk
// stops at the boundary of the fetched window, so the result is the
// part of the history that is available locally.
//
// It also returns the depth of the listed history, the length of the longest
// ancestry path between the listed commits, which is the measure git counts
// the depth of a fetch in.
//
// The result is deliberately not cached: unlike the range of ListRevisions, it
// depends on how deep the local history happens to be.
func (m *nativeGitClient) ListRevisionsAll(limit int) ([]string, int, error) {
	cached := false
	var err error

	if m.OnRevList != nil {
		done := m.OnRevList(m.repoURL)
		defer func() {
			done(cached, err == nil)
		}()
	}

	// --parents appends the parents of every commit to its line, which is
	// what the depth of the history is calculated from.
	args := []string{"rev-list", "--all", "--date-order", "--parents"}
	if limit > 0 {
		args = append(args, "-n", strconv.Itoa(limit))
	}
	var out string
	out, err = m.runCmd(args...)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to list all the local commits: %w", err)
	}
	if out == "" {
		return nil, 0, nil
	}
	revisions, depth := revisionsWithDepth(strings.Split(out, "\n"))
	return revisions, depth, nil
}

// revisionsWithDepth reads the lines of `git rev-list --parents`, each of
// which holds a commit followed by its parents, and returns the commits in the
// order they were listed together with the length of the longest ancestry path
// between them.
//
// The number of commits of a history is not the depth git counts for a fetch:
// git counts the generations along the ancestry paths of a commit, so merging
// a branch of its own adds its commits to the history while adding only as
// many generations as the longer side of the merge holds. Taking the number of
// commits for the depth therefore overestimates how deep the fetched window
// reaches, and a fetch asked for a depth the window already has leaves the
// window as it is, so the incremental search would stop deepening the history
// before it could find its answer.
func revisionsWithDepth(lines []string) ([]string, int) {
	revisions := make([]string, 0, len(lines))
	parents := make(map[string][]string, len(lines))
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		revisions = append(revisions, fields[0])
		parents[fields[0]] = fields[1:]
	}

	// --date-order shows no commit before all of its children, so visiting
	// the commits in the reverse of the listed order visits every parent
	// before the commits that descend from it, and the depth of the parents of
	// a commit is known by the time the commit itself is visited.
	depths := make(map[string]int, len(revisions))
	longest := 0
	for i := len(revisions) - 1; i >= 0; i-- {
		revision := revisions[i]
		deepest := 0
		for _, parent := range parents[revision] {
			// A parent that was not listed is one the walk did not reach: a
			// root commit has no parent at all, the parents of a commit at
			// the boundary of a shallow history are missing from the local
			// repository, and limit cuts the walk short. Such a parent ends
			// the path, which is as deep as the local history reaches.
			if depth, ok := depths[parent]; ok && depth > deepest {
				deepest = depth
			}
		}
		depths[revision] = deepest + 1
		longest = max(longest, depths[revision])
	}
	return revisions, longest
}
