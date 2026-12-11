package nwc

import (
	"crypto/aes"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"github.com/nbd-wtf/go-nostr/nip04"
	"github.com/nbd-wtf/go-nostr/nip44"
)

// Upstream go-nostr's Decrypt functions panic on some malformed input. Our
// fork (go.mod's replace, v0.52.3-cloistr.3) checks lengths itself; these
// check first anyway, so content from a wallet can only ever produce an error
// whichever go-nostr is built in.

// decryptNIP04 refuses an IV that is not one block, and ciphertext that is not
// a whole number of blocks.
func decryptNIP04(content string, key []byte) (string, error) {
	parts := strings.Split(content, "?iv=")
	if len(parts) != 2 {
		return "", errors.New("nip04: want ciphertext?iv=iv")
	}
	ciphertext, err := base64.StdEncoding.DecodeString(parts[0])
	if err != nil {
		return "", fmt.Errorf("nip04: ciphertext: %w", err)
	}
	iv, err := base64.StdEncoding.DecodeString(parts[1])
	if err != nil {
		return "", fmt.Errorf("nip04: iv: %w", err)
	}
	if len(iv) != aes.BlockSize {
		return "", fmt.Errorf("nip04: iv is %d bytes", len(iv))
	}
	if len(ciphertext) == 0 || len(ciphertext)%aes.BlockSize != 0 {
		return "", fmt.Errorf("nip04: ciphertext is %d bytes", len(ciphertext))
	}
	return nip04.Decrypt(content, key)
}

// minNIP44Payload is version, nonce, the shortest padded message, and MAC.
const minNIP44Payload = 1 + 32 + 2 + 32 + 32

// decryptNIP44 refuses line breaks, which the base64 decoder skips: content
// long enough to pass the library's length check can decode to nothing.
func decryptNIP44(content string, key [32]byte) (string, error) {
	if strings.ContainsAny(content, "\r\n") {
		return "", errors.New("nip44: line break in payload")
	}
	payload, err := base64.StdEncoding.DecodeString(content)
	if err != nil {
		return "", fmt.Errorf("nip44: %w", err)
	}
	if len(payload) < minNIP44Payload {
		return "", fmt.Errorf("nip44: payload is %d bytes", len(payload))
	}
	return nip44.Decrypt(content, key)
}
