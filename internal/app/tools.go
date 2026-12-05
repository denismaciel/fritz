package app

import (
	"fritz/internal/config"
	"fritz/internal/prompt"
	"fritz/internal/tool"
)

func defaultToolRegistry() *tool.Registry {
	return toolRegistryForProfile(config.Resolve(config.Sources{
		Defaults: config.DefaultSource(),
	}), prompt.ProfileCoding)
}

func toolRegistryForProfile(cfg config.Runtime, profile prompt.Profile) *tool.Registry {
	return toolRegistryForWorkspace(mustGetwd(), cfg, tool.WorkspaceConfig{}, profile)
}

func toolRegistryForWorkspace(cwd string, cfg config.Runtime, workspace tool.WorkspaceConfig, profile prompt.Profile) *tool.Registry {
	registry := tool.NewRegistry()
	registerCodingTools(registry, cwd, cfg, workspace)
	if profile == prompt.ProfileGateway {
		registerGatewayTools(registry, cwd)
	}
	return registry
}

func registerCodingTools(registry *tool.Registry, cwd string, cfg config.Runtime, workspace tool.WorkspaceConfig) {
	root := cwd
	var fileOps tool.FileOperations
	var bashOptions []tool.BashToolOption
	var discoveryOptions []tool.DiscoveryToolOption
	if workspace.Enabled() {
		root = workspace.Root
		fileOps = tool.NewWorkspaceFileOperations(workspace)
		bashOptions = append(bashOptions, tool.WithBashSpillDir(workspace.ResolvedSpillDir()))
		if workspace.CommandSandbox == tool.CommandSandboxFence {
			bashOptions = append(bashOptions, tool.WithBashOperations(tool.NewFenceBashOperations(workspace)))
		}
		discoveryOptions = append(discoveryOptions, tool.WithDiscoveryFileOperations(fileOps), tool.WithGrepBackend(tool.GrepBackendGo))
	}
	bashOptions = append(bashOptions, tool.WithDefaultTimeout(cfg.CommandTimeout))
	registry.Register(tool.NewBashTool(root, bashOptions...))
	if fileOps != nil {
		registry.Register(tool.NewEditTool(root, 128*1024, tool.WithEditFileOperations(fileOps)))
		registry.Register(tool.NewFindTool(root, discoveryOptions...))
		registry.Register(tool.NewGrepTool(root, discoveryOptions...))
		registry.Register(tool.NewLsTool(root, discoveryOptions...))
		registry.Register(tool.NewReadTool(root, 128*1024, tool.WithReadFileOperations(fileOps)))
		registry.Register(tool.NewWriteTool(root, tool.WithWriteFileOperations(fileOps)))
	} else {
		registry.Register(tool.NewEditTool(root, 128*1024))
		registry.Register(tool.NewFindTool(root))
		registry.Register(tool.NewGrepTool(root))
		registry.Register(tool.NewLsTool(root))
		registry.Register(tool.NewReadTool(root, 128*1024))
		registry.Register(tool.NewWriteTool(root))
	}
	registry.Register(tool.NewWebSearchTool(cfg.GeminiAPIKey, cfg.GeminiEndpoint))
}

func registerGatewayTools(registry *tool.Registry, root string) {
	registry.Register(tool.NewReminderDeleteTool(root))
	registry.Register(tool.NewReminderListTool(root))
	registry.Register(tool.NewReminderSetTool(root))
	registry.Register(tool.NewSecretDeleteTool(root))
	registry.Register(tool.NewSecretListTool(root))
	registry.Register(tool.NewSecretSetTool(root))
}
