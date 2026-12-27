package isolatedimage

// isolatedArtifact pins one official Linux provider CLI release. SHA256 is the
// digest of the downloaded URL; a non-empty TarMember names the single
// executable to extract from that .tar.gz.
type isolatedArtifact struct {
	Version   string
	URL       string
	SHA256    string
	TarMember string
}

const (
	isolatedOSLinux       = "linux"
	isolatedArchAMD64     = "amd64"
	isolatedArchARM64     = "arm64"
	isolatedClaudeVersion = "2.1.355"
	agentAntigravity      = "antigravity"
)

type isolatedArtifactKey struct {
	Agent string
	Arch  string
}

// isolatedManifest is the only source of provider binaries for isolated
// dispatch. Provider updates require bumping these pins.
var isolatedManifest = map[isolatedArtifactKey]isolatedArtifact{
	{"claude", isolatedArchAMD64}: {
		Version: isolatedClaudeVersion,
		URL:     "https://downloads.claude.ai/claude-code-releases/2.1.355/linux-x64/claude",
		SHA256:  "74c5538dddbdbacc701f55ada9b49f5b28790929678fcefe7e2e0c0331e48eb2",
	},
	{"claude", isolatedArchARM64}: {
		Version: isolatedClaudeVersion,
		URL:     "https://downloads.claude.ai/claude-code-releases/2.1.355/linux-arm64/claude",
		SHA256:  "9122e782be1afe2477fc686d38ef821670a92d5a9ae1b7a24835bf924b4d9947",
	},
	{"codex", isolatedArchAMD64}: {
		Version:   "0.179.0",
		URL:       "https://registry.npmjs.org/@openai/codex/-/codex-0.179.0-linux-x64.tgz",
		SHA256:    "d30846a4ec4cf6176887936b204af7cf2125c06869958194856a4cc5d08e4810",
		TarMember: "package/vendor/x86_64-unknown-linux-musl/bin/codex",
	},
	{"codex", isolatedArchARM64}: {
		Version:   "0.179.0",
		URL:       "https://registry.npmjs.org/@openai/codex/-/codex-0.179.0-linux-arm64.tgz",
		SHA256:    "8a712f8d26f108851f47c6c0ae84d6992b2e885bf5ef7754327824226307c233",
		TarMember: "package/vendor/aarch64-unknown-linux-musl/bin/codex",
	},
	{agentAntigravity, isolatedArchAMD64}: {
		Version:   "1.6.3",
		URL:       "https://storage.googleapis.com/antigravity-public/antigravity-cli/1.6.3-6436761342181376/linux-x64/cli_linux_x64.tar.gz",
		SHA256:    "1896de6a1430d1d3d2441dacba76750fa1c525186acb7bdba4fd1a17d727417d",
		TarMember: "antigravity",
	},
	{agentAntigravity, isolatedArchARM64}: {
		Version:   "1.6.3",
		URL:       "https://storage.googleapis.com/antigravity-public/antigravity-cli/1.6.3-6436761342181376/linux-arm/cli_linux_arm64.tar.gz",
		SHA256:    "5706f8bdf8214035790e93fd4c334a330c139fe1b1812ec56eb41c0d322e6fac",
		TarMember: "antigravity",
	},
	{"grok", isolatedArchAMD64}: {
		Version: "1.0.116",
		URL:     "https://storage.googleapis.com/grok-build-public-artifacts/cli/grok-1.0.116-linux-x86_64",
		SHA256:  "96b7d436d7405eb8b4da5ad5fd9f97c900b8d63175682aa41db119a5ec1c29c0",
	},
	{"grok", isolatedArchARM64}: {
		Version: "1.0.116",
		URL:     "https://storage.googleapis.com/grok-build-public-artifacts/cli/grok-1.0.116-linux-aarch64",
		SHA256:  "a6ca2d0d93579b4f035037e791e0c2079929a4c905ce61a6fe037ce82636f07c",
	},
	{"muse", isolatedArchAMD64}: {
		Version: "1.5.1-R11278.1",
		URL:     "https://lookaside.facebook.com/lookaside/muse/download/?channel=muse&version=1.5.1-R11278.1&file=muse-x86-linux",
		SHA256:  "2b1058e2aff3ed9e5d80c07a9e293ba90f27409efae0b1d9dff728c32197fbec",
	},
	{"muse", isolatedArchARM64}: {
		Version: "1.5.1-R11278.1",
		URL:     "https://lookaside.facebook.com/lookaside/muse/download/?channel=muse&version=1.5.1-R11278.1&file=muse-aarch64-linux",
		SHA256:  "132420aa4fc4fc53adfea24443274bc62fe5648a44987854096803fc47e9f0de",
	},
}

// PinnedVersion returns the release shared by both architectures, including any
// build suffix, or an empty string for an unknown provider.
func PinnedVersion(agent string) string {
	return isolatedManifest[isolatedArtifactKey{agent, isolatedArchAMD64}].Version
}
