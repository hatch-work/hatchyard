package oidckeys

// NewMemStoreForTest gives the external conformance test the in-memory store.
func NewMemStoreForTest() KeyStore { return newMemStore() }
