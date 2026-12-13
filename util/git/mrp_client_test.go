package git

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// createTestRepo creates a repository with the given number of commits, each
// of which changes a file in one of three application directories.
func createTestRepo(t *testing.T, commits int) string {
	t.Helper()
	origin := initTestRepo(t)
	for i := 1; i <= commits; i++ {
		dir := filepath.Join(origin, "app"+strconv.Itoa(i%3))
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "f.txt"), []byte(strings.Repeat("x", i)), 0o644))
		require.NoError(t, runCmd(origin, "git", "add", "-A"))
		require.NoError(t, runCmd(origin, "git", "commit", "-m", "commit "+strconv.Itoa(i)))
	}
	return origin
}

// revisionAt returns the SHA of the commit the given number of commits below
// the tip of the repository.
func revisionAt(t *testing.T, repo string, below int) string {
	t.Helper()
	out, err := outputCmd(repo, "git", "rev-parse", "HEAD~"+strconv.Itoa(below))
	require.NoError(t, err)
	return strings.TrimSpace(string(out))
}

// revisionOf returns the SHA the given revision expression resolves to.
func revisionOf(t *testing.T, repo string, expression string) string {
	t.Helper()
	out, err := outputCmd(repo, "git", "rev-parse", expression)
	require.NoError(t, err)
	return strings.TrimSpace(string(out))
}

func newTestClient(t *testing.T, origin string) Client {
	t.Helper()
	root := t.TempDir()
	client, err := NewClientExt("file://"+origin, root, NopCreds{}, true, false, "", "")
	require.NoError(t, err)
	require.NoError(t, client.Init())
	disableAutoMaintenance(t, root)
	return client
}

func Test_nativeGitClient_HasCommits(t *testing.T) {
	origin := createTestRepo(t, 3)
	client := newTestClient(t, origin)

	hasCommits, err := client.HasCommits()
	require.NoError(t, err)
	assert.False(t, hasCommits, "a freshly initialized repository holds no commit")

	require.NoError(t, client.FetchShallow(1))

	hasCommits, err = client.HasCommits()
	require.NoError(t, err)
	assert.True(t, hasCommits)
}

func Test_nativeGitClient_FetchShallow(t *testing.T) {
	origin := createTestRepo(t, 9)
	client := newTestClient(t, origin)

	shallow, err := client.IsShallow()
	require.NoError(t, err)
	assert.False(t, shallow, "a freshly initialized repository is not shallow")

	boundaries, err := client.ShallowBoundaries()
	require.NoError(t, err)
	assert.Empty(t, boundaries, "a repository without a shallow file has no boundary")

	require.NoError(t, client.FetchShallow(3))

	shallow, err = client.IsShallow()
	require.NoError(t, err)
	assert.True(t, shallow)

	boundaries, err = client.ShallowBoundaries()
	require.NoError(t, err)
	require.Len(t, boundaries, 1)

	target := revisionAt(t, origin, 0)
	window, _, err := client.ListRevisionsFrom(target, 0)
	require.NoError(t, err)
	assert.Len(t, window, 3, "only the fetched portion of the history is available")
	assert.Equal(t, target, window[0], "the walk starts at the revision it is given")
	assert.Equal(t, boundaries[0], window[len(window)-1], "the oldest available commit is the boundary")
}

func Test_nativeGitClient_FetchShallow_InvalidDepth(t *testing.T) {
	origin := createTestRepo(t, 2)
	client := newTestClient(t, origin)

	require.ErrorContains(t, client.FetchShallow(0), "must be positive")
	require.ErrorContains(t, client.FetchShallow(-1), "must be positive")
}

// Test_nativeGitClient_FetchShallow_Deepens covers extending a window with a
// greater depth, the way the incremental search deepens the history it walks.
func Test_nativeGitClient_FetchShallow_Deepens(t *testing.T) {
	origin := createTestRepo(t, 9)
	client := newTestClient(t, origin)
	target := revisionAt(t, origin, 0)

	require.NoError(t, client.FetchShallow(3))
	require.NoError(t, client.FetchShallow(7))

	window, _, err := client.ListRevisionsFrom(target, 0)
	require.NoError(t, err)
	assert.Len(t, window, 7, "a greater depth adds commits to the window instead of replacing it")

	shallow, err := client.IsShallow()
	require.NoError(t, err)
	assert.True(t, shallow)

	// A depth that reaches past the root of the history completes the
	// repository.
	require.NoError(t, client.FetchShallow(100))
	shallow, err = client.IsShallow()
	require.NoError(t, err)
	assert.False(t, shallow)

	// Fetching a complete repository again is a no-op rather than an error.
	require.NoError(t, client.FetchShallow(100))
	window, _, err = client.ListRevisionsFrom(target, 0)
	require.NoError(t, err)
	assert.Len(t, window, 9)
	shallow, err = client.IsShallow()
	require.NoError(t, err)
	assert.False(t, shallow)
}

// Test_nativeGitClient_FetchShallow_BoundsANewBranch pins the reason the
// window is extended with an absolute depth instead of git's --deepen: a ref
// that was created since the last fetch has no boundary of its own, and
// --deepen leaves its history untruncated, so that it arrives complete.
func Test_nativeGitClient_FetchShallow_BoundsANewBranch(t *testing.T) {
	origin := createTestRepo(t, 12)
	client := newTestClient(t, origin)

	require.NoError(t, client.FetchShallow(3))

	// A branch that forks below the boundary of the window, as a release
	// branch cut from an old commit does.
	root, err := outputCmd(origin, "git", "rev-list", "--max-parents=0", "HEAD")
	require.NoError(t, err)
	require.NoError(t, runCmd(origin, "git", "checkout", "-b", "old-fork", strings.TrimSpace(string(root))))
	for i := 1; i <= 15; i++ {
		require.NoError(t, os.WriteFile(filepath.Join(origin, "fork.txt"), []byte(strconv.Itoa(i)), 0o644))
		require.NoError(t, runCmd(origin, "git", "add", "-A"))
		require.NoError(t, runCmd(origin, "git", "commit", "-m", "fork "+strconv.Itoa(i)))
	}
	forkTip := revisionAt(t, origin, 0)
	require.NoError(t, runCmd(origin, "git", "checkout", "master"))

	require.NoError(t, client.FetchShallow(5))

	window, _, err := client.ListRevisionsFrom(forkTip, 0)
	require.NoError(t, err)
	assert.Len(t, window, 5, "the history of the new branch has to be bounded by the depth of the fetch")
}

func Test_nativeGitClient_Unshallow(t *testing.T) {
	origin := createTestRepo(t, 9)
	client := newTestClient(t, origin)
	target := revisionAt(t, origin, 0)

	require.NoError(t, client.FetchShallow(2))
	require.NoError(t, client.Unshallow())

	shallow, err := client.IsShallow()
	require.NoError(t, err)
	assert.False(t, shallow)

	boundaries, err := client.ShallowBoundaries()
	require.NoError(t, err)
	assert.Empty(t, boundaries)

	window, _, err := client.ListRevisionsFrom(target, 0)
	require.NoError(t, err)
	assert.Len(t, window, 9)
}

// Test_nativeGitClient_FetchShallow_Tags covers a revision that only a tag
// points at: the incremental fetch keeps fetching tags, so an application
// whose target revision is a tag is still found.
func Test_nativeGitClient_FetchShallow_Tags(t *testing.T) {
	origin := createTestRepo(t, 9)
	tagged := revisionAt(t, origin, 7)
	require.NoError(t, runCmd(origin, "git", "tag", "-a", "v1", "-m", "release", tagged))
	// The tagged commit is far below the tip, so no window of this size would
	// reach it through the branch.
	client := newTestClient(t, origin)
	require.NoError(t, client.FetchShallow(2))

	assert.True(t, client.IsRevisionPresent(tagged), "the commit of the tag is fetched with its own window")
}

// Test_nativeGitClient_DiffTree_ShallowBoundary pins the reason why a commit
// at the boundary of a shallow history must never be examined: its parents are
// missing, so git reports no changed files for it even though it changed one.
func Test_nativeGitClient_DiffTree_ShallowBoundary(t *testing.T) {
	origin := createTestRepo(t, 9)
	client := newTestClient(t, origin)
	target := revisionAt(t, origin, 0)

	require.NoError(t, client.FetchShallow(3))

	boundaries, err := client.ShallowBoundaries()
	require.NoError(t, err)
	require.Len(t, boundaries, 1)

	files, err := client.DiffTree(boundaries[0])
	require.NoError(t, err)
	assert.Empty(t, files, "the boundary commit reports no changed files although it changed one")

	// The same commit reports its changed files once its parent is available.
	require.NoError(t, client.FetchShallow(6))
	files, err = client.DiffTree(boundaries[0])
	require.NoError(t, err)
	assert.NotEmpty(t, files)

	// A commit above the boundary is examined correctly from the start.
	window, _, err := client.ListRevisionsFrom(target, 1)
	require.NoError(t, err)
	require.Len(t, window, 1)
	files, err = client.DiffTree(window[0])
	require.NoError(t, err)
	assert.NotEmpty(t, files)
}

func Test_nativeGitClient_ListRevisionsFrom(t *testing.T) {
	origin := createTestRepo(t, 9)
	client := newTestClient(t, origin)
	target := revisionAt(t, origin, 0)
	require.NoError(t, client.FetchShallow(5))

	t.Run("limit", func(t *testing.T) {
		window, depth, err := client.ListRevisionsFrom(target, 2)
		require.NoError(t, err)
		assert.Len(t, window, 2)
		assert.Equal(t, 2, depth, "the depth of a linear history is the number of its commits")
	})

	t.Run("no limit", func(t *testing.T) {
		window, depth, err := client.ListRevisionsFrom(target, 0)
		require.NoError(t, err)
		assert.Len(t, window, 5)
		assert.Equal(t, 5, depth)
	})

	t.Run("not a SHA", func(t *testing.T) {
		_, _, err := client.ListRevisionsFrom("master", 0)
		require.ErrorContains(t, err, "must be SHA")
	})

	t.Run("unknown revision", func(t *testing.T) {
		_, _, err := client.ListRevisionsFrom("0000000000000000000000000000000000000000", 0)
		require.Error(t, err)
	})
}

// Test_nativeGitClient_ShallowBoundaries_SharedHistory pins the assumption the
// incremental change revision search rests on: the boundary of a shallow
// history is a property of the whole repository, not of a single branch. A
// commit that lies at the end of the window of one branch, but whose parents
// were fetched through another branch, is not a boundary and its changed files
// can be read.
func Test_nativeGitClient_ShallowBoundaries_SharedHistory(t *testing.T) {
	origin := t.TempDir()
	require.NoError(t, runCmd(origin, "git", "init", "--initial-branch=main"))
	require.NoError(t, runCmd(origin, "git", "config", "user.email", "test@example.com"))
	require.NoError(t, runCmd(origin, "git", "config", "user.name", "test"))
	disableAutoMaintenance(t, origin)
	for i := 1; i <= 10; i++ {
		require.NoError(t, os.WriteFile(filepath.Join(origin, "main.txt"), []byte(strconv.Itoa(i)), 0o644))
		require.NoError(t, runCmd(origin, "git", "add", "-A"))
		require.NoError(t, runCmd(origin, "git", "commit", "-m", "C"+strconv.Itoa(i)))
	}
	// A branch that forked five commits below the tip, so that both branches
	// share the older part of the history.
	require.NoError(t, runCmd(origin, "git", "checkout", "-b", "feature", "main~5"))
	for i := 1; i <= 3; i++ {
		require.NoError(t, os.WriteFile(filepath.Join(origin, "feature.txt"), []byte(strconv.Itoa(i)), 0o644))
		require.NoError(t, runCmd(origin, "git", "add", "-A"))
		require.NoError(t, runCmd(origin, "git", "commit", "-m", "F"+strconv.Itoa(i)))
	}
	require.NoError(t, runCmd(origin, "git", "checkout", "main"))

	client := newTestClient(t, origin)
	// Eight commits of every branch: the window of main ends at its eighth
	// commit, while the window of the branch reaches the root of the history
	// through the commits the two share.
	require.NoError(t, client.FetchShallow(8))

	boundaries, err := client.ShallowBoundaries()
	require.NoError(t, err)
	require.NotEmpty(t, boundaries, "the history is truncated, so it has a boundary")

	// Every boundary is a commit whose parents are really missing.
	for _, boundary := range boundaries {
		out, err := outputCmd(client.Root(), "git", "rev-parse", boundary+"^@")
		if err != nil {
			continue // a root commit has no parent to look for
		}
		for parent := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
			if parent = strings.TrimSpace(parent); parent != "" {
				assert.False(t, client.IsRevisionPresent(parent),
					"commit %s is a boundary although its parent %s is available", boundary, parent)
			}
		}
	}

	// The eighth commit of main is as deep as its own window reaches, and its
	// parents came with the other branch, so it is examinable like any other.
	deepOnMain := revisionAt(t, origin, 7)
	assert.NotContains(t, boundaries, deepOnMain,
		"a commit whose parents arrived through another branch must not be a boundary")
	files, err := client.DiffTree(deepOnMain)
	require.NoError(t, err)
	assert.Equal(t, []string{"main.txt"}, files)
}

// disableAutoMaintenance turns off the background maintenance of a repository
// under test. Both `git fetch` and `git commit` start `git maintenance run
// --auto --detach`, which outlives the command that started it: it daemonizes,
// so the command is reaped while the maintenance goes on writing in the
// repository. Once a repository holds more commits than
// maintenance.commit-graph.auto, the maintenance writes a commit graph, and a
// test whose repository is a t.TempDir() then races its own cleanup, which
// fails with "directory not empty" when the maintenance re-creates a directory
// under .git that the cleanup has already removed.
func disableAutoMaintenance(t *testing.T, repo string) {
	t.Helper()
	require.NoError(t, runCmd(repo, "git", "config", "maintenance.auto", "false"))
	require.NoError(t, runCmd(repo, "git", "config", "gc.auto", "0"))
}

// initTestRepo creates an empty repository with a committer configured.
func initTestRepo(t *testing.T) string {
	t.Helper()
	origin := t.TempDir()
	require.NoError(t, runCmd(origin, "git", "init", "--initial-branch=master"))
	require.NoError(t, runCmd(origin, "git", "config", "user.email", "test@example.com"))
	require.NoError(t, runCmd(origin, "git", "config", "user.name", "test"))
	disableAutoMaintenance(t, origin)
	return origin
}

// commitFile writes content to a file of the repository and commits it.
func commitFile(t *testing.T, repo string, file string, content int) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(repo, file), []byte(strconv.Itoa(content)), 0o644))
	require.NoError(t, runCmd(repo, "git", "add", "-A"))
	require.NoError(t, runCmd(repo, "git", "commit", "-m", file+" "+strconv.Itoa(content)))
}

// commitAppFile writes the content to the file of the given application
// directory and commits it.
func commitAppFile(t *testing.T, repo string, dir string, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Join(repo, dir), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repo, dir, "f.txt"), []byte(content), 0o644))
	require.NoError(t, runCmd(repo, "git", "add", "-A"))
	require.NoError(t, runCmd(repo, "git", "commit", "-m", dir+" "+content))
}

// newTestNativeClient returns the client of a repository as the concrete type,
// for the methods that the Client interface does not hold yet.
func newTestNativeClient(t *testing.T, origin string) *nativeGitClient {
	t.Helper()
	client, ok := newTestClient(t, origin).(*nativeGitClient)
	require.True(t, ok, "the test client has to be the native git client")
	return client
}

// branchedTestRepo creates a repository whose trunk is short while another
// branch holds a long history of its own, both growing from the same root
// commit. A fetch of a given depth therefore reaches much deeper along the
// branch than the whole trunk is long.
func branchedTestRepo(t *testing.T, trunk int, branch int) string {
	t.Helper()
	origin := initTestRepo(t)
	commitFile(t, origin, "base.txt", 0)
	require.NoError(t, runCmd(origin, "git", "checkout", "-b", "long"))
	for i := 1; i <= branch; i++ {
		commitFile(t, origin, "long.txt", i)
	}
	require.NoError(t, runCmd(origin, "git", "checkout", "master"))
	for i := 1; i <= trunk; i++ {
		commitFile(t, origin, "trunk.txt", i)
	}
	return origin
}

// mergeTestRepo creates a repository whose history holds a branch that was
// merged back into the trunk, so that the number of its commits is greater
// than the number of generations along its longest ancestry path.
func mergeTestRepo(t *testing.T, trunk int, side int) string {
	t.Helper()
	origin := initTestRepo(t)
	commitFile(t, origin, "base.txt", 0)
	require.NoError(t, runCmd(origin, "git", "checkout", "-b", "side"))
	for i := 1; i <= side; i++ {
		commitFile(t, origin, "side.txt", i)
	}
	require.NoError(t, runCmd(origin, "git", "checkout", "master"))
	for i := 1; i <= trunk; i++ {
		commitFile(t, origin, "trunk.txt", i)
	}
	require.NoError(t, runCmd(origin, "git", "merge", "--no-ff", "-m", "merge side", "side"))
	// The branch is deleted so that the trunk is the only ref: git counts the
	// depth of a fetch from the tip of every ref, and the tip of the branch is
	// a parent of the merge commit, so keeping it would let a fetch reach
	// deeper along the side of the merge than its depth.
	require.NoError(t, runCmd(origin, "git", "branch", "-D", "side"))
	return origin
}

// Test_nativeGitClient_ListRevisionsFrom_Depth covers the depth of a history
// whose branches were merged: git counts the depth of a fetch in generations
// along the ancestry paths of a commit, so a merge adds the commits of its
// side to the history while adding only as many generations as its longer
// side holds.
func Test_nativeGitClient_ListRevisionsFrom_Depth(t *testing.T) {
	// 1 base commit, 8 commits of the side branch, 3 commits of the trunk and
	// the merge commit: 13 commits along a longest ancestry path of 10, the
	// merge commit above the 8 commits of the side branch above the base.
	origin := mergeTestRepo(t, 3, 8)
	client := newTestClient(t, origin)
	target := revisionAt(t, origin, 0)

	require.NoError(t, client.Fetch(""))

	window, depth, err := client.ListRevisionsFrom(target, 0)
	require.NoError(t, err)
	assert.Len(t, window, 13)
	assert.Equal(t, 10, depth, "the depth is the length of the longest ancestry path, not the number of commits")
	assert.Equal(t, target, window[0], "the walk starts at the revision it is given")
}

// Test_nativeGitClient_ListRevisionsFrom_DepthOfWindow pins what the depth is
// measured for: a window of the history fetched with a given depth has to
// measure as deep as the fetch asked for, so that the incremental search can
// ask the next fetch for a greater depth and really deepen the window. The
// number of commits of the window is greater than that depth, and asking a
// fetch for it would skip over history the search has not seen yet.
func Test_nativeGitClient_ListRevisionsFrom_DepthOfWindow(t *testing.T) {
	origin := mergeTestRepo(t, 3, 8)
	client := newTestClient(t, origin)
	target := revisionAt(t, origin, 0)

	require.NoError(t, client.FetchShallow(4))

	window, depth, err := client.ListRevisionsFrom(target, 0)
	require.NoError(t, err)
	assert.Equal(t, 4, depth, "the window is as deep as the fetch asked for")
	assert.Greater(t, len(window), depth, "the window holds more commits than its depth")

	// Deepening the window by the measured depth reaches commits the search
	// has not seen, which a depth taken from the number of commits would have
	// skipped.
	require.NoError(t, client.FetchShallow(depth+3))
	deeper, depth, err := client.ListRevisionsFrom(target, 0)
	require.NoError(t, err)
	assert.Equal(t, 7, depth)
	assert.Greater(t, len(deeper), len(window))
}

func Test_revisionsWithDepth(t *testing.T) {
	// A history of a merge of two branches, newest first: the merge commit m,
	// the single commit a of one side, the two commits b1 and b2 of the other
	// and the commit r they both fork from. The longest ancestry path holds
	// four of the five commits.
	lines := []string{
		"m a b1",
		"a r",
		"b1 b2",
		"b2 r",
		"r",
	}
	revisions, depth := revisionsWithDepth(lines)
	assert.Equal(t, []string{"m", "a", "b1", "b2", "r"}, revisions)
	assert.Equal(t, 4, depth)

	t.Run("linear history", func(t *testing.T) {
		revisions, depth := revisionsWithDepth([]string{"c b", "b a", "a"})
		assert.Equal(t, []string{"c", "b", "a"}, revisions)
		assert.Equal(t, 3, depth)
	})

	t.Run("parents outside the walk", func(t *testing.T) {
		// The oldest commit of a window sits at the boundary of a shallow
		// history: its parent is not available, and the path ends at it.
		revisions, depth := revisionsWithDepth([]string{"c b", "b a"})
		assert.Equal(t, []string{"c", "b"}, revisions)
		assert.Equal(t, 2, depth)
	})

	t.Run("no commits", func(t *testing.T) {
		revisions, depth := revisionsWithDepth(nil)
		assert.Empty(t, revisions)
		assert.Equal(t, 0, depth)
	})
}

// Test_nativeGitClient_ListRevisionsAll covers the history of every ref of the
// local repository, which is what the depth of a fetched window has to be
// measured over: git counts the depth of a fetch from the tip of every ref, so
// the history of one revision is only a part of what the window holds.
func Test_nativeGitClient_ListRevisionsAll(t *testing.T) {
	// A trunk of nine commits and a branch of three that forked five commits
	// below its tip, so that the two share the older part of the history.
	origin := createTestRepo(t, 9)
	require.NoError(t, runCmd(origin, "git", "checkout", "-b", "feature", "master~5"))
	for i := 1; i <= 3; i++ {
		commitFile(t, origin, "feature.txt", i)
	}
	require.NoError(t, runCmd(origin, "git", "checkout", "master"))
	target := revisionAt(t, origin, 0)

	client := newTestNativeClient(t, origin)
	require.NoError(t, client.Fetch(""))

	t.Run("every ref", func(t *testing.T) {
		window, depth, err := client.ListRevisionsFrom(target, 0)
		require.NoError(t, err)
		require.Len(t, window, 9)
		require.Equal(t, 9, depth)

		all, allDepth, err := client.ListRevisionsAll(0)
		require.NoError(t, err)
		assert.Len(t, all, 12, "the commits of the branch belong to the local history as well")
		assert.Subset(t, all, window, "the history of a single revision is a part of the whole")
		// The trunk holds the longest ancestry path: the branch forked four
		// commits above the root and added three of its own.
		assert.Equal(t, 9, allDepth)

		seen := make(map[string]bool, len(all))
		for _, revision := range all {
			assert.False(t, seen[revision], "commit %s is listed twice, which would count its generation twice", revision)
			seen[revision] = true
		}
	})

	t.Run("limit", func(t *testing.T) {
		all, depth, err := client.ListRevisionsAll(2)
		require.NoError(t, err)
		assert.Len(t, all, 2)
		// A limited walk cuts the ancestry paths of the commits it lists, so
		// the depth it reports is only a lower bound of the depth of the
		// history: the two commits are either the tip of a ref and its
		// parent, or the tips of the two refs, depending on whether git had
		// to break a tie between equal commit dates.
		assert.Positive(t, depth)
		assert.LessOrEqual(t, depth, 2)
	})

	t.Run("a commit only a tag points at", func(t *testing.T) {
		origin := createTestRepo(t, 3)
		require.NoError(t, runCmd(origin, "git", "checkout", "-b", "released"))
		commitFile(t, origin, "release.txt", 1)
		tagged := revisionAt(t, origin, 0)
		require.NoError(t, runCmd(origin, "git", "tag", "-a", "v1", "-m", "release"))
		require.NoError(t, runCmd(origin, "git", "checkout", "master"))
		// Only the tag keeps the commit reachable, and the incremental fetch
		// keeps fetching tags, so its history is on disk and counts towards
		// the depth of the window.
		require.NoError(t, runCmd(origin, "git", "branch", "-D", "released"))

		client := newTestNativeClient(t, origin)
		require.NoError(t, client.Fetch(""))

		all, depth, err := client.ListRevisionsAll(0)
		require.NoError(t, err)
		assert.Contains(t, all, tagged)
		assert.Equal(t, 4, depth)
	})

	t.Run("nothing fetched", func(t *testing.T) {
		client := newTestNativeClient(t, createTestRepo(t, 3))

		all, depth, err := client.ListRevisionsAll(0)
		require.NoError(t, err, "a repository without a single ref is not an error")
		assert.Empty(t, all)
		assert.Equal(t, 0, depth)
	})
}

// Test_nativeGitClient_ListRevisionsAll_DepthOfWindow pins why the depth of a
// window cannot be measured from the current revision alone. The trunk of this
// repository is shorter than the window, so measured from its tip the history
// looks three commits deep, while the window really reaches fifty commits deep
// along another branch. A fetch asked for the smaller of the two would discard
// the history the greater one stands for.
func Test_nativeGitClient_ListRevisionsAll_DepthOfWindow(t *testing.T) {
	origin := branchedTestRepo(t, 2, 60)
	client := newTestNativeClient(t, origin)
	trunkTip := revisionAt(t, origin, 0)

	require.NoError(t, client.FetchShallow(50))

	shallow, err := client.IsShallow()
	require.NoError(t, err)
	require.True(t, shallow, "the branch is longer than the window, so the history is truncated")

	trunk, trunkDepth, err := client.ListRevisionsFrom(trunkTip, 0)
	require.NoError(t, err)
	assert.Len(t, trunk, 3, "the whole trunk is the root commit and the two above it")
	assert.Equal(t, 3, trunkDepth)

	all, depth, err := client.ListRevisionsAll(0)
	require.NoError(t, err)
	assert.Equal(t, 50, depth, "the window is as deep as the fetch asked for, along the longest branch")
	assert.Len(t, all, 53, "the window of the branch, the two commits of the trunk and the root they share")

	// The revision of an application may be missing from the window
	// altogether, and then its history offers nothing at all to measure,
	// while the window on disk is still fifty commits deep.
	out, err := outputCmd(origin, "git", "rev-parse", "long~55")
	require.NoError(t, err)
	absent := strings.TrimSpace(string(out))
	require.False(t, client.IsRevisionPresent(absent), "the commit lies below the boundary of the window")
	_, _, err = client.ListRevisionsFrom(absent, 0)
	require.Error(t, err)
}

// commitRevisions returns the revisions of the branch the repository has
// checked out, newest first. It is read from the origin, which is the only one
// of the two repositories of a test that has a work tree.
func commitRevisions(t *testing.T, repo string) []string {
	t.Helper()
	out, err := outputCmd(repo, "git", "rev-list", "HEAD")
	require.NoError(t, err)
	return strings.Fields(string(out))
}

// acceptPath returns a FirstDiffTree filter that accepts a commit that changed
// the given path.
func acceptPath(path string, calls *[][]string) func([]string) bool {
	return func(files []string) bool {
		if calls != nil {
			*calls = append(*calls, files)
		}
		return slices.Contains(files, path)
	}
}

// fakeDiffTreeCache is the diff tree cache of a client under test. It counts
// its reads and writes so that a test can tell what was answered from it.
type fakeDiffTreeCache struct {
	files map[string][]string
	gets  int
	sets  int
}

func (c *fakeDiffTreeCache) GetDiffTree(_, revision string) ([]string, error) {
	c.gets++
	if files, ok := c.files[revision]; ok {
		return files, nil
	}
	return nil, errors.New("cache miss")
}

func (c *fakeDiffTreeCache) SetDiffTree(_, revision string, files []string) error {
	c.sets++
	c.files[revision] = files
	return nil
}

// diffTreeCacheModes are the two configurations every FirstDiffTree test is
// run in: a client that reads every walk from git, and a client that also has
// a diff tree cache, which answers whatever an earlier walk of the same test
// has already written to it. The two have to agree on every answer.
var diffTreeCacheModes = []struct {
	name   string
	cached bool
}{
	{name: "without the diff tree cache", cached: false},
	{name: "with the diff tree cache", cached: true},
}

// newTestClientCaching returns the client of a repository, with a diff tree
// cache of its own when cached is true. The cache is returned as well, and is
// nil when the client was given none.
func newTestClientCaching(t *testing.T, origin string, cached bool) (Client, *fakeDiffTreeCache) {
	t.Helper()
	var (
		cache *fakeDiffTreeCache
		opts  []ClientOpts
	)
	if cached {
		cache = &fakeDiffTreeCache{files: map[string][]string{}}
		opts = append(opts, WithDiffTreeCache(cache))
	}
	root := t.TempDir()
	client, err := NewClientExt("file://"+origin, root, NopCreds{}, true, false, "", "", opts...)
	require.NoError(t, err)
	require.NoError(t, client.Init())
	disableAutoMaintenance(t, root)
	return client, cache
}

func Test_nativeGitClient_FirstDiffTree(t *testing.T) {
	origin := createTestRepo(t, 9)
	revisions := commitRevisions(t, origin)
	require.Len(t, revisions, 9)

	for _, mode := range diffTreeCacheModes {
		t.Run(mode.name, func(t *testing.T) {
			client, _ := newTestClientCaching(t, origin, mode.cached)
			require.NoError(t, client.Fetch(""))
			firstDiffTreeCases(t, client, revisions)
		})
	}
}

// firstDiffTreeCases holds the cases of Test_nativeGitClient_FirstDiffTree,
// which are run against a client of either cache mode over the nine commits
// of createTestRepo.
func firstDiffTreeCases(t *testing.T, client Client, revisions []string) {
	t.Helper()

	t.Run("returns the newest revision the filter accepts", func(t *testing.T) {
		// createTestRepo writes to app1, app2 and app0 in turn, so of its nine
		// commits the seventh is the newest one that touched app1.
		var calls [][]string
		revision, err := client.FirstDiffTree(revisions, acceptPath("app1/f.txt", &calls))
		require.NoError(t, err)
		assert.Equal(t, revisions[2], revision, "commit 7 of 9 is the newest one that changed app1")
		assert.Equal(t, [][]string{{"app0/f.txt"}, {"app2/f.txt"}, {"app1/f.txt"}}, calls,
			"the filter sees the changed files of the revisions down to the answer, and of no other")
	})

	t.Run("filter accepts none", func(t *testing.T) {
		revision, err := client.FirstDiffTree(revisions, acceptPath("nowhere/f.txt", nil))
		require.NoError(t, err)
		assert.Empty(t, revision)
	})

	t.Run("no revisions", func(t *testing.T) {
		revision, err := client.FirstDiffTree(nil, func([]string) bool {
			t.Error("the filter was called without a revision to examine")
			return true
		})
		require.NoError(t, err)
		assert.Empty(t, revision)
	})

	t.Run("invalid revision", func(t *testing.T) {
		_, err := client.FirstDiffTree([]string{revisions[0], "HEAD~1"}, acceptPath("app1/f.txt", nil))
		require.ErrorContains(t, err, "must be SHA")
	})

	t.Run("reads the same changed files as DiffTree", func(t *testing.T) {
		for _, revision := range revisions {
			files, err := client.DiffTree(revision)
			require.NoError(t, err)
			var seen [][]string
			first, err := client.FirstDiffTree([]string{revision}, acceptPath("nowhere/f.txt", &seen))
			require.NoError(t, err)
			assert.Empty(t, first)
			if len(files) == 0 {
				// The root commit of the repository, which the filter is
				// not called for.
				assert.Empty(t, seen, "revision %s", revision)
				continue
			}
			require.Len(t, seen, 1)
			assert.Equal(t, files, seen[0], "revision %s", revision)
		}
	})
}

// Test_nativeGitClient_FirstDiffTree_LongWalk covers a walk long enough that
// git has to be fed its revisions while its output is being read, which is
// what a single run of it over a whole range comes down to.
func Test_nativeGitClient_FirstDiffTree_LongWalk(t *testing.T) {
	const commits = 250
	origin := createTestRepo(t, commits)
	revisions := commitRevisions(t, origin)
	require.Len(t, revisions, commits)

	for _, mode := range diffTreeCacheModes {
		t.Run(mode.name, func(t *testing.T) {
			client, _ := newTestClientCaching(t, origin, mode.cached)
			require.NoError(t, client.Fetch(""))

			// The answer sits near the bottom of the walk, so the run is read
			// almost to its end. Every commit of the repository but its root
			// one changed a file, so the filter is called once per revision
			// and the revision it accepts is the one at that position of the
			// walk.
			want := commits - 3
			var calls int
			revision, err := client.FirstDiffTree(revisions, func([]string) bool {
				calls++
				return calls == want
			})
			require.NoError(t, err)
			assert.Equal(t, revisions[want-1], revision, "the walk reads the run almost to its end")
			assert.Equal(t, want, calls, "the filter is not called past the answer")
		})
	}
}

// Test_nativeGitClient_FirstDiffTree_EmptyAndRootCommits pins that a commit
// git reports no changed files for is never the answer: a root and an empty
// commit are passed over instead of ending the walk.
func Test_nativeGitClient_FirstDiffTree_EmptyAndRootCommits(t *testing.T) {
	origin := initTestRepo(t)
	commitAppFile(t, origin, "app0", "root")
	commitAppFile(t, origin, "app1", "wanted")
	require.NoError(t, runCmd(origin, "git", "commit", "--allow-empty", "-m", "empty"))

	// The empty commit, the commit that wrote app1 and the root commit,
	// newest first.
	out, err := outputCmd(origin, "git", "rev-list", "HEAD")
	require.NoError(t, err)
	revisions := strings.Fields(string(out))
	require.Len(t, revisions, 3)

	for _, mode := range diffTreeCacheModes {
		t.Run(mode.name, func(t *testing.T) {
			client, _ := newTestClientCaching(t, origin, mode.cached)
			require.NoError(t, client.Fetch(""))

			// The empty commit and the root commit both report no changed
			// files, so the only revision that can answer is the one that
			// wrote app1.
			revision, err := client.FirstDiffTree(revisions, func(files []string) bool {
				return len(files) > 0
			})
			require.NoError(t, err)
			assert.Equal(t, revisions[1], revision)
		})
	}
}

// Test_nativeGitClient_FirstDiffTree_MergeCommitOneParentChanged covers a
// merge that carried the commits of a side branch over without adding
// anything of its own: its tree is the tree of its second parent, so it
// differs from its first parent by the files the side branch changed and from
// its second parent by nothing at all.
func Test_nativeGitClient_FirstDiffTree_MergeCommitOneParentChanged(t *testing.T) {
	origin := initTestRepo(t)
	commitAppFile(t, origin, "app0", "root")
	require.NoError(t, runCmd(origin, "git", "checkout", "-b", "side"))
	commitAppFile(t, origin, "app1", "side")
	require.NoError(t, runCmd(origin, "git", "checkout", "master"))
	require.NoError(t, runCmd(origin, "git", "merge", "--no-ff", "-m", "merge", "side"))

	// The merge, the commit of the side branch below it and the root commit
	// the two branches share, newest first.
	merge := revisionOf(t, origin, "master")
	revisions := []string{merge, revisionOf(t, origin, "side"), revisionOf(t, origin, "master^1")}

	for _, mode := range diffTreeCacheModes {
		t.Run(mode.name, func(t *testing.T) {
			client, _ := newTestClientCaching(t, origin, mode.cached)
			require.NoError(t, client.Fetch(""))

			var seen [][]string
			revision, err := client.FirstDiffTree(revisions, acceptPath("app1/f.txt", &seen))
			require.NoError(t, err)
			assert.Equal(t, merge, revision, "the merge brought the file in, so it is the answer")
			assert.Equal(t, [][]string{{"app1/f.txt"}}, seen,
				"the filter sees the file the merge brought over from the side branch")
		})
	}
}

// Test_nativeGitClient_FirstDiffTree_MergeCommitBothParentsChanged covers a
// merge of two branches that both moved on: it differs from either of its
// parents by the files the other branch changed.
func Test_nativeGitClient_FirstDiffTree_MergeCommitBothParentsChanged(t *testing.T) {
	origin := initTestRepo(t)
	commitAppFile(t, origin, "app0", "root")
	commitAppFile(t, origin, "app1", "master")
	require.NoError(t, runCmd(origin, "git", "checkout", "-b", "side", "HEAD~1"))
	commitAppFile(t, origin, "app2", "side")
	require.NoError(t, runCmd(origin, "git", "checkout", "master"))
	require.NoError(t, runCmd(origin, "git", "merge", "--no-ff", "-m", "merge", "side"))

	// The merge, the commit of the side branch, the commit of master the side
	// branch forked off before, and the root commit, newest first.
	merge := revisionOf(t, origin, "master")
	revisions := []string{
		merge,
		revisionOf(t, origin, "side"),
		revisionOf(t, origin, "master^1"),
		revisionOf(t, origin, "master^1^"),
	}
	// The merge differs from its first parent by the file of the side branch
	// and from its second parent by the file of master, and the filter sees
	// the two together.
	changed := [][]string{{"app2/f.txt", "app1/f.txt"}}

	for _, mode := range diffTreeCacheModes {
		t.Run(mode.name, func(t *testing.T) {
			client, cache := newTestClientCaching(t, origin, mode.cached)
			require.NoError(t, client.Fetch(""))

			// The file the second parent brought in.
			var seen [][]string
			revision, err := client.FirstDiffTree(revisions, acceptPath("app2/f.txt", &seen))
			require.NoError(t, err)
			assert.Equal(t, merge, revision, "the merge brought the file in, so it is the answer")
			assert.Equal(t, changed, seen,
				"the filter sees the changed files of both parents of the merge")

			// The file the first parent brought in. In the cached mode the
			// changed files of the merge are read from the cache this time,
			// which has to hold the files of both of its parents as well.
			seen = nil
			revision, err = client.FirstDiffTree(revisions, acceptPath("app1/f.txt", &seen))
			require.NoError(t, err)
			assert.Equal(t, merge, revision, "the merge brought the file in, so it is the answer")
			assert.Equal(t, changed, seen,
				"the filter sees the changed files of both parents of the merge")

			if cache != nil {
				assert.Equal(t, changed[0], cache.files[merge],
					"the cache holds the changed files of both parents of the merge")
			}
		})
	}
}

// Test_nativeGitClient_FirstDiffTree_ShallowBoundary covers the counterpart of
// Test_nativeGitClient_DiffTree_ShallowBoundary: a commit at the boundary of a
// shallow history reports no changed files here as well, so the caller has to
// keep it out of the walk.
func Test_nativeGitClient_FirstDiffTree_ShallowBoundary(t *testing.T) {
	origin := createTestRepo(t, 9)

	for _, mode := range diffTreeCacheModes {
		t.Run(mode.name, func(t *testing.T) {
			client, _ := newTestClientCaching(t, origin, mode.cached)
			require.NoError(t, client.FetchShallow(3))

			boundaries, err := client.ShallowBoundaries()
			require.NoError(t, err)
			require.Len(t, boundaries, 1)

			var seen [][]string
			revision, err := client.FirstDiffTree(boundaries, acceptPath("app0/f.txt", &seen))
			require.NoError(t, err)
			assert.Empty(t, revision, "the boundary commit reports no changed files although it changed one")
			assert.Empty(t, seen, "the filter is not called for a revision without changed files")

			// The same commit reports its changed files once its parent is
			// available. The empty result of the walk above is deliberately
			// not cached, so the cached mode asks git again here.
			require.NoError(t, client.FetchShallow(6))
			revision, err = client.FirstDiffTree(boundaries, func([]string) bool { return true })
			require.NoError(t, err)
			assert.Equal(t, boundaries[0], revision)
		})
	}
}

// Test_nativeGitClient_FirstDiffTree_Cache covers the diff tree cache: an
// answer the cache holds costs no git at all, and what git is asked for ends
// up in the cache.
func Test_nativeGitClient_FirstDiffTree_Cache(t *testing.T) {
	origin := createTestRepo(t, 9)
	cache := &fakeDiffTreeCache{files: map[string][]string{}}
	root := t.TempDir()
	client, err := NewClientExt("file://"+origin, root, NopCreds{}, true, false, "", "", WithDiffTreeCache(cache))
	require.NoError(t, err)
	require.NoError(t, client.Init())
	disableAutoMaintenance(t, root)
	require.NoError(t, client.Fetch(""))
	revisions := commitRevisions(t, origin)

	// Nothing is cached yet, so the whole walk is read from git. The root
	// commit, which git reports no changed files for, is not written to the
	// cache: an empty result says as much about how much of the history is on
	// disk as it does about the commit.
	revision, err := client.FirstDiffTree(revisions, acceptPath("nowhere/f.txt", nil))
	require.NoError(t, err)
	assert.Empty(t, revision)
	assert.Len(t, cache.files, len(revisions)-1)
	assert.Equal(t, len(revisions)-1, cache.sets)

	cache.gets, cache.sets = 0, 0
	var calls [][]string
	revision, err = client.FirstDiffTree(revisions, acceptPath("app1/f.txt", &calls))
	require.NoError(t, err)
	assert.Equal(t, revisions[2], revision)
	assert.Equal(t, [][]string{{"app0/f.txt"}, {"app2/f.txt"}, {"app1/f.txt"}}, calls,
		"the cache answers the walk with the changed files git read before")
	assert.Equal(t, 3, cache.gets, "the cache is read for the revisions down to the answer and no further")
	assert.Zero(t, cache.sets, "a walk the cache answers writes nothing back")
}

// Test_nativeGitClient_FirstDiffTree_StopsEarly covers a walk that leaves the
// git run long before its end. The run is killed so that it stops reading
// revisions whose answer is no longer wanted, and the kill must not be taken
// for a failure of the diff.
func Test_nativeGitClient_FirstDiffTree_StopsEarly(t *testing.T) {
	const commits = 250
	origin := createTestRepo(t, commits)
	revisions := commitRevisions(t, origin)
	require.Len(t, revisions, commits)

	for _, mode := range diffTreeCacheModes {
		t.Run(mode.name, func(t *testing.T) {
			client, cache := newTestClientCaching(t, origin, mode.cached)
			require.NoError(t, client.Fetch(""))

			var calls int
			revision, err := client.FirstDiffTree(revisions, func([]string) bool {
				calls++
				return true
			})
			require.NoError(t, err)
			assert.Equal(t, revisions[0], revision, "the walk ends at the first revision the filter accepts")
			assert.Equal(t, 1, calls)

			// Only the revisions the walk read are written to the cache, and
			// it read no further than the answer. Whatever git wrote into the
			// pipe past it is discarded instead of parsed.
			if cache != nil {
				assert.Len(t, cache.files, 1, "the run was stopped instead of read to its end")
			}
		})
	}
}
