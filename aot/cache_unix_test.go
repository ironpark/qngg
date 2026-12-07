//go:build unix

package aot

import (
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCacheNewDirCacheCreatesPrivateDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "x", "cache")
	_, err := NewDirCache(dir)
	require.NoError(t, err)

	fi, err := os.Lstat(dir)
	require.NoError(t, err)
	require.Zero(t, fi.Mode().Perm()&0o077, "mode %v", fi.Mode())

	rec, c := newCacheTestCache(t)
	c.Put(CacheKey{1}, []byte("a"))
	require.Empty(t, rec.take())

	fi, err = os.Lstat(c.path(CacheKey{1}))
	require.NoError(t, err)
	require.Equal(t, fs.FileMode(0o600), fi.Mode().Perm())
}

func TestCacheNewDirCacheReportsUnsafeDir(t *testing.T) {
	loose := filepath.Join(t.TempDir(), "loose")
	require.NoError(t, os.Mkdir(loose, 0o700))
	require.NoError(t, os.Chmod(loose, 0o777))

	real := filepath.Join(t.TempDir(), "real")
	require.NoError(t, os.Mkdir(real, 0o700))

	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(real, link))

	for name, dir := range map[string]string{"group/world-writable": loose, "symbolic link": link} {
		t.Run(name, func(t *testing.T) {
			rec := &cacheTestRecorder{}

			// Construction succeeds and reports the directory.
			c, err := NewDirCache(dir, WithCacheErrorHandler(rec.handle))
			require.NoError(t, err)
			rec.requireReported(t, errCacheDirUnsafe)

			// Every load compiles; nothing is read or written there.
			require.False(t, cacheTestLoad(t, c, cacheTestModuleA(), cacheTestManifestA()))
			rec.requireReported(t, errCacheDirUnsafe)
			require.False(t, cacheTestLoad(t, c, cacheTestModuleA(), cacheTestManifestA()))

			entries, err := os.ReadDir(dir)
			require.NoError(t, err)
			require.Empty(t, entries)
		})
	}
}

func TestCacheSymlinkedFileIsMiss(t *testing.T) {
	rec, cache := newCacheTestCache(t)
	cacheTestWarm(t, rec, cache, cacheTestModuleA(), cacheTestManifestA())

	// Move the valid file elsewhere (into another private directory) and
	// leave a symbolic link to it in its place.
	path := cache.path(cacheTestKeyA(t))
	elsewhere := filepath.Join(t.TempDir(), "artifact")
	require.NoError(t, os.Rename(path, elsewhere))
	require.NoError(t, os.Symlink(elsewhere, path))

	target, err := os.ReadFile(elsewhere)
	require.NoError(t, err)

	_, ok := cache.Get(cacheTestKeyA(t))
	require.False(t, ok)
	require.NotEmpty(t, rec.take(), "a symbolic link is reported, not an ordinary miss")

	require.False(t, cacheTestLoad(t, cache, cacheTestModuleA(), cacheTestManifestA()))
	require.NotEmpty(t, rec.take())

	// Put replaced the link itself, without writing through it.
	fi, err := os.Lstat(path)
	require.NoError(t, err)
	require.True(t, fi.Mode().IsRegular())

	after, err := os.ReadFile(elsewhere)
	require.NoError(t, err)
	require.Equal(t, target, after)

	require.True(t, cacheTestLoad(t, cache, cacheTestModuleA(), cacheTestManifestA()))
	require.Empty(t, rec.take())
}

func TestCacheSymlinkedDirIsMiss(t *testing.T) {
	rec, cache := newCacheTestCache(t)
	cacheTestWarm(t, rec, cache, cacheTestModuleA(), cacheTestManifestA())

	// Swap the directory for a symbolic link to a (valid, private) copy.
	moved := cache.dir + ".moved"
	require.NoError(t, os.Rename(cache.dir, moved))
	require.NoError(t, os.Symlink(moved, cache.dir))

	_, ok := cache.Get(cacheTestKeyA(t))
	require.False(t, ok)
	rec.requireReported(t, errCacheDirUnsafe)

	// Neither read nor written through the link.
	require.False(t, cacheTestLoad(t, cache, cacheTestModuleA(), cacheTestManifestA()))
	rec.requireReported(t, errCacheDirUnsafe)
	require.False(t, cacheTestLoad(t, cache, cacheTestModuleA(), cacheTestManifestA()))

	entries, err := os.ReadDir(moved)
	require.NoError(t, err)
	require.Len(t, entries, 1)

	// Restoring the real directory restores hits.
	require.NoError(t, os.Remove(cache.dir))
	require.NoError(t, os.Rename(moved, cache.dir))
	rec.take()
	require.True(t, cacheTestLoad(t, cache, cacheTestModuleA(), cacheTestManifestA()))
	require.Empty(t, rec.take())
}

func TestCacheLooseDirPermissionsIsMiss(t *testing.T) {
	for _, mode := range []fs.FileMode{0o777, 0o770, 0o702} {
		t.Run(mode.String(), func(t *testing.T) {
			rec, cache := newCacheTestCache(t)
			cacheTestWarm(t, rec, cache, cacheTestModuleA(), cacheTestManifestA())

			require.NoError(t, os.Chmod(cache.dir, mode))
			t.Cleanup(func() { _ = os.Chmod(cache.dir, 0o700) })

			_, ok := cache.Get(cacheTestKeyA(t))
			require.False(t, ok)
			rec.requireReported(t, errCacheDirUnsafe)

			// The artifact is not trusted and nothing is written.
			require.False(t, cacheTestLoad(t, cache, cacheTestModuleA(), cacheTestManifestA()))
			rec.requireReported(t, errCacheDirUnsafe)

			require.NoError(t, os.Chmod(cache.dir, 0o700))
			require.True(t, cacheTestLoad(t, cache, cacheTestModuleA(), cacheTestManifestA()))
			require.Empty(t, rec.take())
		})
	}
}

func TestCacheLooseFilePermissionsIsMiss(t *testing.T) {
	for _, mode := range []fs.FileMode{0o666, 0o620, 0o602} {
		t.Run(mode.String(), func(t *testing.T) {
			rec, cache := newCacheTestCache(t)
			cacheTestWarm(t, rec, cache, cacheTestModuleA(), cacheTestManifestA())

			path := cache.path(cacheTestKeyA(t))
			require.NoError(t, os.Chmod(path, mode))

			_, ok := cache.Get(cacheTestKeyA(t))
			require.False(t, ok)
			rec.requireReported(t, errCacheFileUnsafe)

			require.False(t, cacheTestLoad(t, cache, cacheTestModuleA(), cacheTestManifestA()))
			rec.requireReported(t, errCacheFileUnsafe)

			// The rewrite restored 0o600.
			fi, err := os.Stat(path)
			require.NoError(t, err)
			require.Equal(t, fs.FileMode(0o600), fi.Mode().Perm())
			require.True(t, cacheTestLoad(t, cache, cacheTestModuleA(), cacheTestManifestA()))
			require.Empty(t, rec.take())
		})
	}

	// Read-only for others is fine.
	rec, cache := newCacheTestCache(t)
	cacheTestWarm(t, rec, cache, cacheTestModuleA(), cacheTestManifestA())
	require.NoError(t, os.Chmod(cache.path(cacheTestKeyA(t)), 0o644))
	require.True(t, cacheTestLoad(t, cache, cacheTestModuleA(), cacheTestManifestA()))
	require.Empty(t, rec.take())
}

func TestCacheNonRegularFileIsMiss(t *testing.T) {
	rec, cache := newCacheTestCache(t)

	// A FIFO must neither block the open nor be read.
	require.NoError(t, syscall.Mkfifo(cache.path(cacheTestKeyA(t)), 0o600))

	_, ok := cache.Get(cacheTestKeyA(t))
	require.False(t, ok)
	rec.requireReported(t, errCacheFileUnsafe)

	require.NoError(t, os.Remove(cache.path(cacheTestKeyA(t))))

	// A directory in place of the file.
	require.NoError(t, os.Mkdir(cache.path(cacheTestKeyA(t)), 0o700))

	_, ok = cache.Get(cacheTestKeyA(t))
	require.False(t, ok)
	rec.requireReported(t, errCacheFileUnsafe)
}

func TestCacheReadOnlyDirStillCompiles(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write to a read-only directory")
	}

	rec, cache := newCacheTestCache(t)
	require.NoError(t, os.Chmod(cache.dir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(cache.dir, 0o700) })

	mod, hit, err := loadModule(cacheTestEngine(t), cache, cacheTestProfile, cacheTestModuleA().wasm(t), cacheTestManifestA())
	require.NoError(t, err)
	require.False(t, hit)
	mod.Close()

	// The failed Put was reported (the directory itself passed validation).
	errs := rec.take()
	require.Len(t, errs, 1)
	require.ErrorIs(t, errs[0], fs.ErrPermission)
	require.NotErrorIs(t, errs[0], errCacheDirUnsafe)

	require.False(t, cacheTestLoad(t, cache, cacheTestModuleA(), cacheTestManifestA()))
	require.Len(t, rec.take(), 1)
}

func TestCacheRemovedDirIsRecreated(t *testing.T) {
	rec, cache := newCacheTestCache(t)
	cacheTestWarm(t, rec, cache, cacheTestModuleA(), cacheTestManifestA())

	require.NoError(t, os.RemoveAll(cache.dir))

	// A vanished directory is an ordinary miss; Put recreates it privately.
	require.False(t, cacheTestLoad(t, cache, cacheTestModuleA(), cacheTestManifestA()))
	require.Empty(t, rec.take())

	fi, err := os.Lstat(cache.dir)
	require.NoError(t, err)
	require.Zero(t, fi.Mode().Perm()&0o077)
	require.True(t, cacheTestLoad(t, cache, cacheTestModuleA(), cacheTestManifestA()))
}

// A cache that cannot be written to never fails a compilation.
func TestCacheReadOnlyDirCompileSucceeds(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write to a read-only directory")
	}

	rec, cache := newCacheTestCache(t)
	require.NoError(t, os.Chmod(cache.dir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(cache.dir, 0o700) })

	for range 2 {
		mod := compileSource(t, srcLifecycle, Config{Cache: cache})
		require.False(t, mod.CacheHit())

		in := instantiate(t, mod)
		got, err := mustFunc(t, in, "add").CallFloat64(t.Context(), 1, 2)
		require.NoError(t, err)
		require.Equal(t, 3.0, got) //nolint:testifylint // exact integer

		errs := rec.take()
		require.Len(t, errs, 1)
		require.ErrorIs(t, errs[0], fs.ErrPermission)
	}
}
