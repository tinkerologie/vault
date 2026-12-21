package handlers

import "github.com/tinkerologie/vault/internal/engine"

// Host is what this server can back up beyond Docker: GET /vms, /folders,
// /plugins and /zfs list it, and the stale-item scan checks job items against
// its inventory. LocalHost reads the machine Vault runs on.
type Host interface {
	VMs() ([]engine.BackupItem, error)
	Folders() ([]engine.BackupItem, error)
	Plugins() ([]engine.BackupItem, error)
	ZFSDatasets() ([]engine.BackupItem, error)
	Inventory() engine.LiveInventory
}

// LocalHost is the Host Vault runs on.
type LocalHost struct{}

// VMs lists libvirt domains.
func (LocalHost) VMs() ([]engine.BackupItem, error) {
	h, err := engine.NewVMHandler() //nolint:staticcheck // platform-dependent: stub always returns error on non-Linux
	if err != nil {                 //nolint:staticcheck // platform-dependent: stub always returns error on non-Linux
		return nil, err
	}
	return h.ListItems() //nolint:staticcheck // platform-dependent
}

// Folders lists folder presets, such as the Flash Drive.
func (LocalHost) Folders() ([]engine.BackupItem, error) {
	h, err := engine.NewFolderHandler()
	if err != nil {
		return nil, err
	}
	return h.ListItems()
}

// Plugins lists installed Unraid plugins.
func (LocalHost) Plugins() ([]engine.BackupItem, error) {
	h, err := engine.NewPluginHandler() //nolint:staticcheck // platform-dependent: stub always returns error on non-Linux
	if err != nil {                     //nolint:staticcheck // platform-dependent: stub always returns error on non-Linux
		return nil, err
	}
	return h.ListItems() //nolint:staticcheck // platform-dependent
}

// ZFSDatasets lists ZFS filesystems and volumes.
func (LocalHost) ZFSDatasets() ([]engine.BackupItem, error) {
	h, err := engine.NewZFSHandler() //nolint:staticcheck // platform-dependent: stub always returns error on non-Linux
	if err != nil {                  //nolint:staticcheck // platform-dependent: stub always returns error on non-Linux
		return nil, err
	}
	return h.ListItems() //nolint:staticcheck // platform-dependent
}

// Inventory takes one snapshot of what exists on the machine.
func (LocalHost) Inventory() engine.LiveInventory {
	return engine.GatherInventory()
}

// hostOrLocal returns h, or LocalHost when h is nil.
func hostOrLocal(h Host) Host {
	if h == nil {
		return LocalHost{}
	}
	return h
}
