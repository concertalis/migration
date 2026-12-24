//go:build race

package sqltest_test

// The race detector slows the pure-Go SQLite engine by about an order of
// magnitude, so the long-step script uses fewer rows under it.
const cteRowsPerSecond = 120_000
