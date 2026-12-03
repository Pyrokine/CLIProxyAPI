//go:build !unix

package codex

func isPlatformDefiniteClaimFailure(error) bool {
	return false
}
