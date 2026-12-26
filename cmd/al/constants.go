package main

import "github.com/conn-castle/agent-layer/internal/messages"

const (
	commandInit     = messages.InitUse
	commandUpdate   = messages.UpdateUse
	commandUpgrade  = messages.UpgradeUse
	commandDispatch = messages.DispatchUse
	commandSkills   = messages.SkillsUse
	unknownVersion  = "unknown"
	noSyncFlag      = "--no-sync"
	noSyncPrefix    = "--no-sync="

	flagUserConfig       = "--user-config"
	flagUserConfigPrefix = "--user-config="
)
