module github.com/hyperized/demod1090

go 1.26

require (
	github.com/gdamore/tcell/v2 v2.13.9
	github.com/hyperized/modes v0.1.0
	github.com/hyperized/rtl2832u v0.1.3
	github.com/rivo/tview v0.42.0
)

require (
	github.com/gdamore/encoding v1.0.1 // indirect
	github.com/lucasb-eyer/go-colorful v1.3.0 // indirect
	github.com/rivo/uniseg v0.4.7 // indirect
	golang.org/x/sys v0.43.0 // indirect
	golang.org/x/term v0.37.0 // indirect
	golang.org/x/text v0.31.0 // indirect
)

// Local development: iterate on rtl2832u + modes from sibling
// worktrees so we don't ship a release for every diagnostic
// experiment. Drop these once we've isolated the live-decode
// fix and tagged the next versions.
replace (
	github.com/hyperized/modes => ../modes
	github.com/hyperized/rtl2832u => ../rtl2832u
)
