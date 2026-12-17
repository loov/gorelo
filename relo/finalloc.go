package relo

// The directory a resolvedRelo's declaration lives in after the run is
// rr.TargetDir; finalImportPath gives that package's import path.
// Rewrite-phase code (detach, assemble, consumer, rename edits, imports)
// must use these rather than rr.Group.Pkg, rr.File.Pkg.Path or
// filepath.Dir(rr.TargetFile). Reading source-side state in a rewrite
// context loses concurrent rename and move information and has caused
// real bugs (bc45f06, 7d8c120). TestNoRawIdentityReadsInRewriters in
// finalloc_lint_test.go keeps detach.go and assemble.go free of these
// patterns.

// finalDir returns the directory the relo's declaration will live in
// after the run. It is the same as rr.TargetDir.
func finalDir(rr *resolvedRelo) string {
	return rr.TargetDir
}

// finalImportPath returns the import path of the package the relo's
// declaration will live in after the run, or "" if it cannot be resolved.
func finalImportPath(rr *resolvedRelo) string {
	return guessImportPath(rr.TargetDir)
}
