package wizard

import (
	"github.com/conn-castle/agent-layer/internal/agentoptions"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/install"
)

// runner carries the wizard's injected dependencies.
type runner struct {
	sys               install.System
	syncDir           func(dir string) error
	loadProjectConfig func(root string) (*config.ProjectConfig, error)
	loadConfigLenient func(path string) (*config.Config, error)
	discoverModels    func(agent string, req agentoptions.DiscoveryRequest) ([]string, error)
}

func newRunner() *runner {
	return &runner{
		sys:               install.RealSystem{},
		syncDir:           fsutil.SyncDir,
		loadProjectConfig: loadWizardProjectConfig,
		loadConfigLenient: config.LoadConfigLenient,
		discoverModels:    agentoptions.DiscoverModels,
	}
}
