// In-package test helpers (Codex #1): the lock test hooks are
// unexported, so the external backup_test package reaches them
// through these setters.
package backup

// SetStoreOpenHook installs the hook Write calls right after it
// opens the store, while the shared store lock is held.
func SetStoreOpenHook(fn func()) { afterStoreOpen = fn }

// SetExLockHook installs the hook Restore calls right after it takes
// the exclusive store lock, before the store's existence is checked.
func SetExLockHook(fn func()) { afterExLock = fn }
