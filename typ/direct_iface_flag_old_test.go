//go:build !go1.26

package typ

// abi.Type keeps KindDirectIface in Kind_ before go1.26.
const directIfaceFlagOff = 23
