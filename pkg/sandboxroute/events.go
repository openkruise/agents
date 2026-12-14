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

package sandboxroute

import "context"

// Event carries an observed route or a deletion of the observed resource.
type Event struct {
	Upsert *Route
	Delete *Route
}

type EventHandler func(context.Context, Event)

// Source subscribes to route observations for the process lifetime.
type Source interface {
	Subscribe(context.Context, EventHandler) error
}

// Reader exposes the local route version used to detect lagging observations.
type Reader interface {
	LoadRoute(sandboxID string) (Route, bool)
}
