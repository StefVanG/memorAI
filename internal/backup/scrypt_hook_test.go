// In-package test helper: the scrypt work factor is unexported, so
// the external backup_test package reaches it through this setter.
package backup

// TestScryptWorkFactor is the low log2 work factor the tests encrypt
// with: age's default (18) costs seconds per archive under -race and
// pushed this package's run past several minutes on CI.
const TestScryptWorkFactor = 10

// SetScryptWorkFactor sets the log2 work factor the backup's scrypt
// recipient uses (0 = age's default, the factor the shipped binary
// writes).
func SetScryptWorkFactor(n int) { scryptWorkFactor = n }
