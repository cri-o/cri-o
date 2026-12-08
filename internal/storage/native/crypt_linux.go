package native

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/containers/ocicrypt"
	encconfig "github.com/containers/ocicrypt/config"
	oci "github.com/opencontainers/image-spec/specs-go/v1"
)

type layerStream struct {
	reader    io.Reader
	mediaType string
}

func decryptLayerStream(
	input io.Reader,
	desc *oci.Descriptor,
	keys *encconfig.DecryptConfig,
) (layerStream, error) {
	mediaType, encrypted := strings.CutSuffix(desc.MediaType, "+encrypted")
	if !encrypted {
		return layerStream{reader: input, mediaType: mediaType}, nil
	}

	if keys == nil || len(keys.Parameters) == 0 {
		return layerStream{}, errors.New("encrypted layers require decryption keys")
	}

	plaintext, err := openEncryptedStream(keys, input, desc)
	if err != nil {
		return layerStream{}, fmt.Errorf("decrypt layer: %w", err)
	}

	return layerStream{reader: plaintext, mediaType: mediaType}, nil
}

func openEncryptedStream(
	keys *encconfig.DecryptConfig,
	input io.Reader,
	desc *oci.Descriptor,
) (stream io.Reader, retErr error) {
	// Malformed cipher parameters must fail the pull without panicking in
	// an encryption provider.
	defer func() {
		if recover() != nil {
			stream = nil
			retErr = errors.New("invalid encrypted layer cipher parameters")
		}
	}()

	// ocicrypt does not return the original compressed digest for its
	// current cipher. The caller checks the ciphertext digest and the
	// uncompressed diffID named by the manifest's image configuration.
	stream, _, retErr = ocicrypt.DecryptLayer(keys, input, *desc, false)

	return stream, retErr
}

func (s layerStream) verify() error {
	// Complete the decryption stream, even if a decompressor stopped at its
	// frame boundary. ocicrypt checks the ciphertext MAC at EOF.
	_, err := io.Copy(io.Discard, s.reader)

	return err
}
