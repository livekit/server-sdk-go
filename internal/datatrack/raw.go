// Copyright 2026 LiveKit, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package datatrack

// The functions in this file are for package bridge. They are package-level
// functions, not methods, so that the aliased types in package datatrack get
// no new exported methods.

// WithDeclaredE2EE publishes the track as encrypted without an encryptor. The
// packets must already carry the E2EE extension.
func WithDeclaredE2EE() PublishOption {
	return func(options *PublishOptions) {
		options.declaredE2EE = true
	}
}
