package label

import (
	"math/rand/v2"
	"regexp"
	"testing"
)

// TestCanonicalLabelValidation checks that isValidCanonicalLabel() and
// isValidCanonicalRepo() accept the same strings as the patterns they
// implement, using strings obtained by randomly mutating valid labels.
func TestCanonicalLabelValidation(t *testing.T) {
	labelRegexp := regexp.MustCompile("^" + validCanonicalLabelPattern + "$")
	repoRegexp := regexp.MustCompile("^" + validCanonicalRepoPattern + "$")

	seeds := []string{
		"@@com_github_buildbarn_bb_storage+",
		"@@com_github_buildbarn_bb_storage+//:foo",
		"@@com_github_buildbarn_bb_storage+//cmd/hello_world:go_default_library",
		"@@rules_go+0.50.1//go/private:context.bzl",
		"@@protobuf+33.0-rc.1-x.0//src/google/protobuf:any_proto",
		"@@gazelle++abcdef+go_deps+org_golang_x_lint//:lint",
		"@@gazelle+0.39.1+go2345+go_deps+bazel_gazelle_go_repository_config",
		"@@rules_foo+++my_repo//a/.../b:..",
		"@@bazel_tools+//tools/cpp:ℕ ⊆ ℕ₀",
		"@@_builtins+//:x",
		"@@m+++_builtins//...:...",
		"@@a.b-c_d+1.0.0-0.a-b//x",
	}
	alphabet := []string{
		"@", "+", "/", ":", ".", "-", "_", "\\", "\n", "\x7f", " ", "a", "z", "Z", "0", "1", "2", "7", "8", "é", "\xff", "//", "..", "+go_deps+",
	}
	r := rand.New(rand.NewPCG(1, 2))
	check := func(s string) {
		if got, want := isValidCanonicalLabel(s), labelRegexp.MatchString(s); got != want {
			t.Errorf("isValidCanonicalLabel(%#v) = %t, while the pattern yields %t", s, got, want)
		}
		if got, want := isValidCanonicalRepo(s), repoRegexp.MatchString(s); got != want {
			t.Errorf("isValidCanonicalRepo(%#v) = %t, while the pattern yields %t", s, got, want)
		}
		if len(s) > 2 {
			if got, want := isValidCanonicalRepo(s[2:]), repoRegexp.MatchString(s[2:]); got != want {
				t.Errorf("isValidCanonicalRepo(%#v) = %t, while the pattern yields %t", s[2:], got, want)
			}
		}
	}
	for _, seed := range seeds {
		check(seed)
		for i := 0; i < 20000; i++ {
			s := seed
			for edits := 1 + r.IntN(3); edits > 0; edits-- {
				position := r.IntN(len(s) + 1)
				switch r.IntN(3) {
				case 0:
					// Insertion.
					s = s[:position] + alphabet[r.IntN(len(alphabet))] + s[position:]
				case 1:
					// Deletion.
					if position < len(s) {
						s = s[:position] + s[position+1:]
					}
				case 2:
					// Replacement.
					if position < len(s) {
						s = s[:position] + alphabet[r.IntN(len(alphabet))] + s[position+1:]
					}
				}
			}
			check(s)
		}
	}
}
