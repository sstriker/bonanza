package analysis

import (
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	model_fetch_pb "bonanza.build/pkg/proto/model/fetch"
)

func parseSubresourceIntegrity(integrity string) (*model_fetch_pb.SubresourceIntegrityBuilder, error) {
	dash := strings.IndexByte(integrity, '-')
	if dash < 0 {
		return nil, errors.New("subresource integrity does not contain a dash")
	}

	hashAlgorithmStr := integrity[:dash]
	hashAlgorithmValue, ok := model_fetch_pb.SubresourceIntegrity_HashAlgorithm_value[strings.ToUpper(hashAlgorithmStr)]
	if !ok {
		return nil, fmt.Errorf("unknown hash algorithm %#v", hashAlgorithmStr)
	}
	hashAlgorithm := model_fetch_pb.SubresourceIntegrity_HashAlgorithm(hashAlgorithmValue)

	hashStr := integrity[dash+1:]
	hash, err := base64.StdEncoding.DecodeString(hashStr)
	if err != nil {
		return nil, fmt.Errorf("invalid hash %#v: %w", hashStr, err)
	}

	return (&model_fetch_pb.SubresourceIntegrityBuilder{}).
		SetHashAlgorithm(model_fetch_pb.SubresourceIntegrity_HashAlgorithm(hashAlgorithm)).
		SetHash(hash), nil
}

func parseSubresourceIntegrityOrSHA256(integrity, sha256 string) (*model_fetch_pb.SubresourceIntegrityBuilder, error) {
	if integrity != "" {
		return parseSubresourceIntegrity(integrity)
	}
	if sha256 != "" {
		sha256Bytes, err := hex.DecodeString(sha256)
		if err != nil {
			return nil, fmt.Errorf("invalid sha256: %w", err)
		}
		return (&model_fetch_pb.SubresourceIntegrityBuilder{}).
			SetHashAlgorithm(model_fetch_pb.SubresourceIntegrity_SHA256).
			SetHash(sha256Bytes), nil
	}
	return nil, nil
}
