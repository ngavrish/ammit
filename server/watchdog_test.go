package main

import "testing"

func TestMergeManual(t *testing.T) {
	cases := []struct {
		out  string
		cmd  string
		want bool
	}{
		{out: "manual merge required for https://github.com/o/r/pull/1", cmd: "", want: true},
		{out: "403 auto-merge disabled: human merge required", cmd: "", want: true},
		{out: "", cmd: "echo manual merge required for {pr}", want: true},
		{out: "Merged pull request #1", cmd: "gh pr merge {pr}", want: false},
		{out: "Merge conflict in file.go", cmd: "gh pr merge {pr}", want: false},
	}
	for _, mergeCase := range cases {
		if actual := mergeManual(mergeCase.out, mergeCase.cmd); actual != mergeCase.want {
			t.Errorf("mergeManual(%q, %q) = %v, want %v", mergeCase.out, mergeCase.cmd, actual, mergeCase.want)
		}
	}
}
