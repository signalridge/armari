package oauth

// RegistrableDomainForTest exposes registrableDomain to the external test package.
func RegistrableDomainForTest(h string) string { return registrableDomain(h) }

// TruncateMiddleForTest exposes truncateMiddle to the external test package.
func TruncateMiddleForTest(s string, n int) string { return truncateMiddle(s, n) }
