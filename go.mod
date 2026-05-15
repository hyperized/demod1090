module github.com/hyperized/demod1090

go 1.26

require (
	github.com/hyperized/modes v0.1.0
	github.com/hyperized/rtl2832u v0.1.3
)

require golang.org/x/sys v0.43.0 // indirect

// Local development: iterate on rtl2832u + modes from sibling
// worktrees so we don't ship a release for every diagnostic
// experiment. Drop these once we've isolated the live-decode
// fix and tagged the next versions.
replace (
	github.com/hyperized/modes => ../modes
	github.com/hyperized/rtl2832u => ../rtl2832u
)
