// Package oci provides utilities for referring to images stored in
// registries that implement the OCI Distribution Specification.
package oci

import (
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"bonanza.build/pkg/encoding/protorecord"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
)

const (
	// imageReferencePrefix is the prefix of strings that refer to
	// images stored in registries.
	imageReferencePrefix = "docker://"

	// dockerHubRegistry is the host that serves the registry API of
	// Docker Hub.
	dockerHubRegistry = "registry-1.docker.io"
)

// isLowerAlphanumeric returns whether a character is a lowercase
// letter or a digit.
func isLowerAlphanumeric(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= '0' && b <= '9'
}

// isValidRegistry returns whether a string is a registry host, as
// defined by the reference grammar of Docker and containerd: DNS labels
// separated by "." or a bracketed IPv6 address, optionally followed by
// ":" and a port number. Only lowercase letters are permitted.
//
// https://github.com/distribution/reference/blob/main/reference.go
func isValidRegistry(s string) bool {
	host := s
	if colon := strings.LastIndexByte(s, ':'); colon > strings.LastIndexByte(s, ']') {
		host = s[:colon]
		port := s[colon+1:]
		if port == "" {
			return false
		}
		for i := 0; i < len(port); i++ {
			if b := port[i]; b < '0' || b > '9' {
				return false
			}
		}
	}

	if address, ok := strings.CutPrefix(host, "["); ok {
		address, ok = strings.CutSuffix(address, "]")
		if !ok || address == "" {
			return false
		}
		for i := 0; i < len(address); i++ {
			if b := address[i]; !(b >= 'a' && b <= 'f' || b >= '0' && b <= '9' || b == ':') {
				return false
			}
		}
		return true
	}

	// DNS labels start and end with a letter or digit, and may
	// contain hyphens in between.
	for label := range strings.SplitSeq(host, ".") {
		if label == "" || !isLowerAlphanumeric(label[0]) || !isLowerAlphanumeric(label[len(label)-1]) {
			return false
		}
		for i := 1; i < len(label)-1; i++ {
			if b := label[i]; !isLowerAlphanumeric(b) && b != '-' {
				return false
			}
		}
	}
	return true
}

// isValidRepository returns whether a string is a repository name, as
// defined by the OCI Distribution Specification: one or more components
// separated by "/", each consisting of runs of lowercase letters and
// digits separated by ".", "_", "__" or one or more "-".
//
// https://github.com/opencontainers/distribution-spec/blob/main/spec.md#pulling-manifests
func isValidRepository(s string) bool {
	for component := range strings.SplitSeq(s, "/") {
		for i := 0; ; {
			start := i
			for i < len(component) && isLowerAlphanumeric(component[i]) {
				i++
			}
			if i == start {
				return false
			}
			if i == len(component) {
				break
			}

			start = i
			for i < len(component) && !isLowerAlphanumeric(component[i]) {
				i++
			}
			if separator := component[start:i]; separator != "." && separator != "_" && separator != "__" && strings.Trim(separator, "-") != "" {
				return false
			}
		}
	}
	return true
}

// isValidTag returns whether a string is a tag, as defined by the OCI
// Distribution Specification: up to 128 letters, digits, "_", "." and
// "-", of which the first is not "." or "-".
//
// https://github.com/opencontainers/distribution-spec/blob/main/spec.md#pulling-manifests
func isValidTag(s string) bool {
	if s == "" || len(s) > 128 || s[0] == '.' || s[0] == '-' {
		return false
	}
	for i := 0; i < len(s); i++ {
		if b := s[i]; !(b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '_' || b == '.' || b == '-') {
			return false
		}
	}
	return true
}

// ParseImageReference parses a string of shape
// "docker://${registry}/${repository}[:${tag}]@sha256:${hex}", which
// refers to an image manifest or image index stored in a registry.
//
// The digest is required, as tags are mutable. A tag preceding the
// digest is permitted, but discarded. The same rules as containerd,
// skopeo and crane are applied to the name:
//
//   - If the first component of the name contains neither "." nor ":"
//     and is not "localhost", it is not a registry, and the image is
//     stored on Docker Hub. Otherwise it is the host of the registry,
//     optionally followed by a port number. As host names are not
//     case sensitive, it is converted to lower case.
//   - Docker Hub is accessed through registry-1.docker.io, which is
//     also used for "docker.io" and "index.docker.io".
//   - Repositories on Docker Hub having a single component are placed
//     in "library/".
func ParseImageReference(value string) (protorecord.Built[model_analysis_pb.OciImageReferenceView], error) {
	name, ok := strings.CutPrefix(value, imageReferencePrefix)
	if !ok {
		return protorecord.Built[model_analysis_pb.OciImageReferenceView]{}, fmt.Errorf("the image does not start with %#v", imageReferencePrefix)
	}

	name, digestHex, hasDigest := strings.Cut(name, "@sha256:")
	var tag string
	if lastSlash, lastColon := strings.LastIndexByte(name, '/'), strings.LastIndexByte(name, ':'); lastColon > lastSlash {
		name, tag = name[:lastColon], name[lastColon+1:]
		if !isValidTag(tag) {
			return protorecord.Built[model_analysis_pb.OciImageReferenceView]{}, fmt.Errorf("the image names invalid tag %#v", tag)
		}
	}
	if !hasDigest {
		if tag != "" {
			return protorecord.Built[model_analysis_pb.OciImageReferenceView]{}, fmt.Errorf("the image names tag %#v without a digest; write %s%s@sha256:<hex>", tag, imageReferencePrefix, name)
		}
		return protorecord.Built[model_analysis_pb.OciImageReferenceView]{}, fmt.Errorf("the image has no digest; write %s%s@sha256:<hex>", imageReferencePrefix, name)
	}
	digest, err := hex.DecodeString(digestHex)
	if err != nil || len(digest) != 32 || strings.ToLower(digestHex) != digestHex {
		return protorecord.Built[model_analysis_pb.OciImageReferenceView]{}, errors.New("the digest of the image is not 64 lowercase hexadecimal digits")
	}

	registry, repository := dockerHubRegistry, name
	if first, remainder, ok := strings.Cut(name, "/"); ok && (strings.ContainsAny(first, ".:") || first == "localhost") {
		registry, repository = strings.ToLower(first), remainder
		if !isValidRegistry(registry) {
			return protorecord.Built[model_analysis_pb.OciImageReferenceView]{}, fmt.Errorf("the image names invalid registry %#v", first)
		}
		if registry == "docker.io" || registry == "index.docker.io" {
			registry = dockerHubRegistry
		}
	}
	if registry == dockerHubRegistry && !strings.Contains(repository, "/") {
		repository = "library/" + repository
	}
	if !isValidRepository(repository) {
		return protorecord.Built[model_analysis_pb.OciImageReferenceView]{}, fmt.Errorf("the image names invalid repository %#v", repository)
	}

	return (&model_analysis_pb.OciImageReferenceBuilder{}).
		SetRegistry(registry).
		SetRepository(repository).
		SetManifestSha256(digest).
		Build(), nil
}
