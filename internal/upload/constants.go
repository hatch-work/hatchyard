package upload

// Every limit, name list and marker of an upload, in one place. The caps
// and skip reasons the console shares are defined once in the gateway's
// model and named here; the gateway, the client, the docs and the tests
// refer to these, never to the same values written again.

import "github.com/hatch-work/hatchyard/internal/gateway/model"

// The caps of one upload.
const (
	// MaxFiles is the most files one upload may hold. Skipped secret files
	// and archives count; ignored files do not.
	MaxFiles = model.UploadMaxFiles
	// MaxFileBytes is the most one file may hold, after decoding.
	MaxFileBytes = model.UploadMaxFileBytes
	// MaxTotalBytes is the most the kept files may hold together, after
	// decoding.
	MaxTotalBytes = model.UploadMaxTotalBytes
	// MaxPathBytes is the longest path, in bytes.
	MaxPathBytes = model.UploadMaxPathBytes
	// MaxDepth is the most parts (folders and the file's own name) a path
	// may have.
	MaxDepth = model.UploadMaxPathDepth
	// MaxEnvKeys is the most setting names reported from .env files.
	MaxEnvKeys = 200
	// MaxEnvKeyLen is the longest setting name reported.
	MaxEnvKeyLen = 128
	// MaxSkipped is the most skipped entries an answer lists.
	MaxSkipped = 500
)

// The caps of a multipart upload's parts and of its body.
const (
	// MaxPathPart caps a path part.
	MaxPathPart = 1 << 10
	// MaxFieldBytes caps a text part.
	MaxFieldBytes = 4 << 10
	// MaxFields is the most text parts.
	MaxFields = 64
	// BodyMargin is the room a multipart body has over MaxTotalBytes for
	// its part headers, its paths, and the files it skips.
	BodyMargin = model.UploadBodyMargin
	// MaxBody is the most a multipart body may hold.
	MaxBody = MaxTotalBytes + BodyMargin
)

// MultipartType is the media type of an upload's body.
const MultipartType = "multipart/form-data"

// The part names of a multipart upload.
const (
	// PartPath is the part with a file's relative path; PartFile, right
	// after it, the file's bytes.
	PartPath = "path"
	PartFile = "file"
	// PartRequestedBy names the person who uploads, for the commit.
	PartRequestedBy = "requested_by"
	// PartInputPrefix begins a template input's part: input.<key>.
	PartInputPrefix = "input."
)

// The encodings of a file's content an AI may send.
const (
	EncodingUTF8   = "utf-8"
	EncodingBase64 = "base64"
)

// The reasons a file is skipped.
const (
	// ReasonIgnored: Git's folder, node_modules, macOS's extra files.
	ReasonIgnored = model.UploadSkipIgnored
	// ReasonSecret: a file that holds keys or passwords.
	ReasonSecret = model.UploadSkipSecret
	// ReasonArchive: an archive, which is never expanded.
	ReasonArchive = model.UploadSkipArchive
)

// IgnoredNames are the names (any case) whose files are dropped: a path
// with one of them as any of its parts, a folder or the file's own name,
// is ignored (Ignored).
var IgnoredNames = []string{".git", "node_modules", "__MACOSX", ".DS_Store"}

// EnvFile is the .env file's name. EnvFileNames, EnvFilePrefixes and
// EnvFileSuffix match (any case) it and its variants (.envrc, .env.local,
// .env-prod, .env_dev, prod.env). All are secret, and the names of their
// settings are reported.
const (
	EnvFile       = ".env"
	EnvFileSuffix = ".env"
)

// EnvFileNames and EnvFilePrefixes: see EnvFile.
var (
	EnvFileNames    = []string{EnvFile, ".envrc"}
	EnvFilePrefixes = []string{".env.", ".env-", ".env_"}
)

// SecretNames, SecretPrefixes and SecretSuffixes match (any case) the
// names of files that are never committed, besides the .env files. A
// name SecretPrefixes matches is not secret when it ends in
// PublicKeySuffix: id_rsa is, id_rsa.pub is not. SecretFolderFiles are
// secret only in a folder of that name: .docker/config.json is, a
// site's own config.json is not. The bare name credentials covers
// .aws/credentials.
var (
	SecretNames = []string{".npmrc", ".netrc", ".git-credentials", ".pgpass", ".htpasswd", ".pypirc",
		"credentials", "credentials.json", "secrets.json"}
	SecretPrefixes    = []string{"id_rsa", "id_dsa", "id_ecdsa", "id_ed25519"}
	SecretSuffixes    = []string{".pem", ".key", ".p12", ".pfx", ".ppk", ".jks", ".keystore", ".kdbx", ".tfvars"}
	SecretFolderFiles = []string{".docker/config.json"}
)

// PublicKeySuffix ends a public key's name, which is not secret.
const PublicKeySuffix = ".pub"

// ArchiveMagic are the first bytes of the archives that are never
// expanded: zip (three forms), gzip, 7z, rar and xz.
var ArchiveMagic = [][]byte{
	[]byte("PK\x03\x04"), []byte("PK\x05\x06"), []byte("PK\x07\x08"),
	{0x1f, 0x8b},
	{'7', 'z', 0xbc, 0xaf, 0x27, 0x1c},
	[]byte("Rar!\x1a\x07"),
	{0xfd, '7', 'z', 'X', 'Z', 0x00},
}

// Bzip2Magic begins a bzip2 archive, followed by a block size digit 1-9.
const Bzip2Magic = "BZh"

// TarMagic is at TarMagicOffset in a tar archive.
const (
	TarMagic       = "ustar"
	TarMagicOffset = 257
)

// ShowPathMax is the longest path an error shows before cutting it short.
const ShowPathMax = 120
