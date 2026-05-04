module github.com/hyperized/demod1090

go 1.26

require github.com/hyperized/rtl2832u v0.0.0

require golang.org/x/sys v0.43.0 // indirect

// Local development: consume the rtl2832u driver from the sibling
// worktree until the module is published. Drop this replace
// directive once a v0.x.y tag exists on github.com/hyperized/rtl2832u
// — and re-enable the gomoddirectives linter in .golangci.yaml.
replace github.com/hyperized/rtl2832u => ../rtl2832u
