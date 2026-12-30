//go:build !unix

package discovery

func trustedSnellBinary(string) bool {
	return false
}
