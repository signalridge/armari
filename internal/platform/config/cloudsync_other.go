//go:build !darwin

package config

func fileProviderDomainID(string) bool { return false }
