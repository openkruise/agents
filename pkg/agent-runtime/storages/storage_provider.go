/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package storages

import (
	"sync"
)

type StorageProvider struct {
	providers map[string]VolumeMountProvider // driverName -> provider
	mutex     sync.RWMutex
}

func NewStorageProvider() VolumeMountProviderRegistry {
	registry := &StorageProvider{
		providers: make(map[string]VolumeMountProvider),
	}
	registry.initializeProviders()
	return registry
}

// initializeSpecificProviders is the injection point for driver-specific
// registrations that must run after the generic ones. It stays nil in community
// builds, where initializeProviders only runs the generic registrations;
// enterprise code assigns it from a same-package inner_*.go init().
var initializeSpecificProviders func(*StorageProvider)

func (isp *StorageProvider) initializeProviders() {
	for _, fn := range initializeProviderFuncs {
		fn(isp)
	}
	// Driver-specific providers run after the generic registrations, in this
	// explicit call order rather than in init-append order: init order across
	// files is a build-tool convention (file name order), not a language
	// guarantee, and a generic registration landing last would silently
	// downgrade a specialized provider.
	if initializeSpecificProviders != nil {
		initializeSpecificProviders(isp)
	}
}

func (isp *StorageProvider) RegisterProvider(driverName string, provider VolumeMountProvider) {
	isp.mutex.Lock()
	defer isp.mutex.Unlock()
	isp.providers[driverName] = provider
}

func (isp *StorageProvider) GetProvider(driverName string) (VolumeMountProvider, bool) {
	isp.mutex.RLock()
	defer isp.mutex.RUnlock()
	// when provider not found return nil
	provider, exists := isp.providers[driverName]
	if !exists {
		return nil, false
	}
	return provider, true
}

func (isp *StorageProvider) IsSupported(driverName string) bool {
	_, exists := isp.GetProvider(driverName)
	return exists
}
