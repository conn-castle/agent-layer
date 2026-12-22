package agentdispatch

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
	isolatedOSLinux   = "linux"
	isolatedArchAMD64 = "amd64"
	isolatedArchARM64 = "arm64"
)

type isolatedArtifactKey struct {
	Agent string
	Arch  string
}

// isolatedManifest is the only source of provider binaries for isolated
// dispatch. Provider updates require bumping these pins.
var isolatedManifest = map[isolatedArtifactKey]isolatedArtifact{
	{AgentClaude, isolatedArchAMD64}: {
		Version: "2.1.354",
		URL:     "https://downloads.claude.ai/claude-code-releases/2.1.354/linux-x64/claude",
		SHA256:  "90de4f327e39b750d9592f5c5254b398f43b5dbc6faa91dc688b7006966ed7e5",
	},
	{AgentClaude, isolatedArchARM64}: {
		Version: "2.1.354",
		URL:     "https://downloads.claude.ai/claude-code-releases/2.1.354/linux-arm64/claude",
		SHA256:  "55193c39ec51dd1c4629b69717761f1ce4ff2fa1f119f8d9d99e5a23c27546ef",
	},
	{AgentCodex, isolatedArchAMD64}: {
		Version:   "0.179.0",
		URL:       "https://registry.npmjs.org/@openai/codex/-/codex-0.179.0-linux-x64.tgz",
		SHA256:    "d30846a4ec4cf6176887936b204af7cf2125c06869958194856a4cc5d08e4810",
		TarMember: "package/vendor/x86_64-unknown-linux-musl/bin/codex",
	},
	{AgentCodex, isolatedArchARM64}: {
		Version:   "0.179.0",
		URL:       "https://registry.npmjs.org/@openai/codex/-/codex-0.179.0-linux-arm64.tgz",
		SHA256:    "8a712f8d26f108851f47c6c0ae84d6992b2e885bf5ef7754327824226307c233",
		TarMember: "package/vendor/aarch64-unknown-linux-musl/bin/codex",
	},
	{AgentAntigravity, isolatedArchAMD64}: {
		Version:   "1.6.1",
		URL:       "https://storage.googleapis.com/antigravity-public/antigravity-cli/1.6.1-5833254750781440/linux-x64/cli_linux_x64.tar.gz",
		SHA256:    "773d7e6bdcd48d5d522e09ffa100b56d3247a95d570f41ad72fe4ce4dd2f963b",
		TarMember: "antigravity",
	},
	{AgentAntigravity, isolatedArchARM64}: {
		Version:   "1.6.1",
		URL:       "https://storage.googleapis.com/antigravity-public/antigravity-cli/1.6.1-5833254750781440/linux-arm/cli_linux_arm64.tar.gz",
		SHA256:    "ca5075ade756035c111c4e7a94387e28aa51d07e2eba7f3cdebd44a01ae895aa",
		TarMember: "antigravity",
	},
	{AgentGrok, isolatedArchAMD64}: {
		Version: "1.0.116",
		URL:     "https://storage.googleapis.com/grok-build-public-artifacts/cli/grok-1.0.116-linux-x86_64",
		SHA256:  "96b7d436d7405eb8b4da5ad5fd9f97c900b8d63175682aa41db119a5ec1c29c0",
	},
	{AgentGrok, isolatedArchARM64}: {
		Version: "1.0.116",
		URL:     "https://storage.googleapis.com/grok-build-public-artifacts/cli/grok-1.0.116-linux-aarch64",
		SHA256:  "a6ca2d0d93579b4f035037e791e0c2079929a4c905ce61a6fe037ce82636f07c",
	},
	{AgentMuse, isolatedArchAMD64}: {
		Version: "1.5.1-R11278.1",
		URL:     "https://lookaside.facebook.com/lookaside/muse/download/?channel=muse&version=1.5.1-R11278.1&file=muse-x86-linux",
		SHA256:  "2b1058e2aff3ed9e5d80c07a9e293ba90f27409efae0b1d9dff728c32197fbec",
	},
	{AgentMuse, isolatedArchARM64}: {
		Version: "1.5.1-R11278.1",
		URL:     "https://lookaside.facebook.com/lookaside/muse/download/?channel=muse&version=1.5.1-R11278.1&file=muse-aarch64-linux",
		SHA256:  "132420aa4fc4fc53adfea24443274bc62fe5648a44987854096803fc47e9f0de",
	},
}
