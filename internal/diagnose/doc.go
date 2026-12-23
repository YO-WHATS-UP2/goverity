// Package diagnose defines Goverity's verdicts and the reasons attached to
// them. Every check ends in exactly one Verdict plus human-readable Reasons
// that explain how it was reached.
package diagnose

// Verdict is the outcome of one verification.
type Verdict string

const (
	// Match: the proxy's content equals a fresh recreation from the
	// repository, and the tag still points where the proxy said it did.
	Match Verdict = "match"

	// TagMovedSameContent: the tag now points at a different commit, but
	// the module content is identical (rebase, re-tag of the same tree).
	TagMovedSameContent Verdict = "tag_moved_same_content"

	// TagMoved: the tag now points at different content, and the proxy's
	// copy matches the commit the tag pointed to when it was fetched.
	// Users get code that is no longer visible at the tag.
	TagMoved Verdict = "tag_moved"

	// SourceMismatch: the proxy's content doesn't match the repository,
	// and no known innocent cause explains it.
	SourceMismatch Verdict = "source_mismatch"

	// Inconclusive: the check couldn't be completed (repository gone,
	// tag deleted, unsupported VCS, network failure...).
	Inconclusive Verdict = "inconclusive"
)
