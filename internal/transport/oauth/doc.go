// Package oauth implements Armari's built-in single-owner OAuth 2.1 Authorization
// Server (spec.md §22.4, M-R-17, M-R-19, M-R-20, M-R-22): authorization code +
// mandatory PKCE S256, RFC 8414 & RFC 9728 metadata, RFC 8707 resource binding,
// RFC 9207 issuer response parameter, opaque hashed tokens in device.db,
// refresh token rotation with reuse detection, instant family revocation,
// preregistered + CIMD (respecting no_upstream) + optional DCR (off by default).
package oauth
