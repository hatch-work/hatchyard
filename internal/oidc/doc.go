// Package oidc holds the wire formats of the console's OpenID Connect
// provider: the discovery document, the ID token and userinfo claims, ID
// token verification against a published key set, and the PKCE (S256)
// checks.
//
// It signs nothing: the signing keys live in package oidckeys, which never
// hands out a private key, and the console signs through oidckeys.Keys.Sign.
package oidc
