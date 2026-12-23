// Package source checks that a module version served by the proxy matches
// its source repository: it compares the proxy's recorded commit with
// where the tag points now, and the checksum database's h1 with a fresh
// recreation of the module zip from git.
package source
