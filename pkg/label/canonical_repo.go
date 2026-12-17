package label

import (
	"errors"
	"strings"
)

// CanonicalRepo corresponds to the canonical name of a repo, without
// the leading "@@". Canonical repo names can refer to a module instance
// (e.g., "rules_go+") or a repo declared by a module extension or repo
// rule (e.g., "gazelle++abcdef+go_deps+org_golang_x_lint" or
// "rules_foo+++my_repo").
type CanonicalRepo struct {
	value string
}

const validCanonicalRepoPattern = validModuleInstancePattern +
	`(\+(` + validModuleExtensionHashPattern + `\+` + validStarlarkIdentifierPattern + `)?\+` + validApparentRepoPattern + `)?`

var errInvalidCanonicalRepo = errors.New("canonical repo must match " + validCanonicalRepoPattern)

// NewCanonicalRepo validates that the provided string is a canonical
// repo name. If so, an instance of CanonicalRepo is returned that wraps
// its value.
func NewCanonicalRepo(value string) (CanonicalRepo, error) {
	if !isValidCanonicalRepo(value) {
		return CanonicalRepo{}, errInvalidCanonicalRepo
	}
	return CanonicalRepo{value: value}, nil
}

// isValidModule returns whether a string matches validModulePattern.
func isValidModule(s string) bool {
	if s == "" || s[0] < 'a' || s[0] > 'z' {
		return false
	}
	for i := 1; i < len(s); i++ {
		if b := s[i]; !(b >= 'a' && b <= 'z' || b >= '0' && b <= '9' || (i < len(s)-1 && (b == '.' || b == '_' || b == '-'))) {
			return false
		}
	}
	return true
}

// isValidVersionIdentifier returns whether a string matches
// versionIdentifierPattern if allowHyphen is false, or
// prereleaseIdentifierPattern if allowHyphen is true. Both permit
// strings consisting of digits only if they don't have leading zeros.
func isValidVersionIdentifier(s string, allowHyphen bool) bool {
	if s == "" {
		return false
	}
	digitsOnly := true
	for i := 0; i < len(s); i++ {
		switch b := s[i]; {
		case b >= '0' && b <= '9':
		case b >= 'a' && b <= 'z', b >= 'A' && b <= 'Z', b == '-' && allowHyphen:
			digitsOnly = false
		default:
			return false
		}
	}
	return !digitsOnly || s == "0" || s[0] != '0'
}

// isValidCanonicalModuleVersion returns whether a string matches
// canonicalModuleVersionPattern.
func isValidCanonicalModuleVersion(s string) bool {
	// Version identifiers cannot contain hyphens, meaning that the
	// first hyphen starts the prerelease identifiers.
	release, prerelease, hasPrerelease := strings.Cut(s, "-")
	for identifier := range strings.SplitSeq(release, ".") {
		if !isValidVersionIdentifier(identifier, false) {
			return false
		}
	}
	if hasPrerelease {
		for identifier := range strings.SplitSeq(prerelease, ".") {
			if !isValidVersionIdentifier(identifier, true) {
				return false
			}
		}
	}
	return true
}

// isValidStarlarkIdentifier returns whether a string matches
// validStarlarkIdentifierPattern.
func isValidStarlarkIdentifier(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if b := s[i]; !(b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b == '_' || (i > 0 && b >= '0' && b <= '9')) {
			return false
		}
	}
	return true
}

// isValidApparentRepo returns whether a string matches
// validApparentRepoPattern.
func isValidApparentRepo(s string) bool {
	if s == "_builtins" {
		return true
	}
	if s == "" || !(s[0] >= 'a' && s[0] <= 'z' || s[0] >= 'A' && s[0] <= 'Z') {
		return false
	}
	for i := 1; i < len(s); i++ {
		if b := s[i]; !(b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '_' || b == '-' || b == '.') {
			return false
		}
	}
	return true
}

// isValidModuleExtensionHash returns whether a string matches
// validModuleExtensionHashPattern.
func isValidModuleExtensionHash(s string) bool {
	if len(s) != 6 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if b := s[i]; !(b >= 'a' && b <= 'z' || b >= '2' && b <= '7') {
			return false
		}
	}
	return true
}

// isValidCanonicalRepo returns whether a string matches
// validCanonicalRepoPattern. It is equivalent to matching it against
// the pattern, but it is considerably faster.
func isValidCanonicalRepo(s string) bool {
	// None of the components of a canonical repo name can contain
	// a "+", meaning that they can be obtained by splitting on it.
	// They are: the module, its version, and optionally the hash
	// and name of a module extension and the name of the repo.
	// Repos declared by repo rules don't have a module extension,
	// causing its hash and name to be replaced by an empty string.
	var components [6]string
	n := 0
	for component := range strings.SplitSeq(s, "+") {
		if n == len(components) {
			return false
		}
		components[n] = component
		n++
	}
	if n < 2 || !isValidModule(components[0]) || (components[1] != "" && !isValidCanonicalModuleVersion(components[1])) {
		return false
	}
	switch n {
	case 2:
		return true
	case 4:
		return components[2] == "" && isValidApparentRepo(components[3])
	case 5:
		return isValidModuleExtensionHash(components[2]) && isValidStarlarkIdentifier(components[3]) && isValidApparentRepo(components[4])
	default:
		return false
	}
}

func (r CanonicalRepo) String() string {
	return r.value
}

// GetModuleInstance strips the name of a module extension and apparent
// repo, if any, from the canonical repo name.
func (r CanonicalRepo) GetModuleInstance() ModuleInstance {
	versionIndex := strings.IndexByte(r.value, '+') + 1
	if offset := strings.IndexByte(r.value[versionIndex:], '+'); offset >= 0 {
		return ModuleInstance{value: r.value[:versionIndex+offset]}
	}
	return ModuleInstance{value: r.value}
}

// GetRootPackage returns the canonical package corresponding to
// top-level package in this repo. This can be used to construct labels
// for files that are typically placed in the root directory of a repo
// (e.g., MODULE.bazel, REPO.bazel).
func (r CanonicalRepo) GetRootPackage() CanonicalPackage {
	return CanonicalPackage{value: "@@" + r.value}
}

// GetModuleExtension returns true if the canonical repo belongs to a
// repo that was declared by a module extension. If so, the name of the
// module extension and apparent repo are returned separately.
func (r CanonicalRepo) GetModuleExtension() (ModuleExtension, ApparentRepo, bool) {
	repoIndex := strings.LastIndexByte(r.value, '+')
	moduleExtension := r.value[:repoIndex]
	if strings.IndexByte(moduleExtension, '+') < 0 {
		return ModuleExtension{}, ApparentRepo{}, false
	}
	return ModuleExtension{value: moduleExtension},
		ApparentRepo{value: r.value[repoIndex+1:]},
		true
}

func (r CanonicalRepo) applyToLabelOrTargetPattern(value string) string {
	if offset := strings.IndexByte(value, '/'); offset > 0 {
		// Translate "@from//x/y:z" to "@@to//x/y:z".
		return "@@" + r.value + value[offset:]
	}
	// Translate "@from" to "@@to//:from".
	return "@@" + r.value + "//:" + strings.TrimLeft(value, "@")
}

// AppendLabel appends a provided absolute label to a canonical repo
// name. Labels that start with two slashes are interpreted as referring
// to targets within this repo. The resulting label is apparent, because
// the provided label value may be prefixed with an apparent repo. It is
// the caller's responsibility to resolve the apparent repo to a
// canonical one.
func (r CanonicalRepo) AppendLabel(l AbsoluteLabel) ApparentLabel {
	if l.value[0] == '@' {
		return ApparentLabel{value: l.value}
	}
	// Absolute labels are already stored in canonical form. The
	// only case in which the target name becomes redundant is when
	// it is in the root package and matches the name of the repo
	// (e.g., "//:foo" relative to "@@foo").
	if targetName, ok := strings.CutPrefix(l.value, "//:"); ok && targetName == r.value {
		return ApparentLabel{value: "@@" + r.value}
	}
	return ApparentLabel{value: "@@" + r.value + l.value}
}
