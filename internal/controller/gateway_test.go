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

package controller

import (
	"errors"
	"fmt"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestWithdrawRoute(t *testing.T) {
	conflict := func() error {
		return apierrors.NewConflict(
			schema.GroupResource{Group: "gateway.networking.k8s.io", Resource: "httproutes"},
			"hyperfleet-route", errors.New("the object has been modified"))
	}
	for _, tt := range []struct {
		name    string
		publish bool
		err     error
		want    bool
	}{
		{name: "published without error keeps the route", publish: true, want: false},
		{name: "pending preparation withdraws", want: true},
		{name: "wrapped conflict keeps the last verified route", err: fmt.Errorf("apply owned HTTPRoute default/hyperfleet-route: %w", conflict()), want: false},
		{name: "conflict after publication keeps the route", publish: true, err: conflict(), want: false},
		{name: "other errors withdraw", err: errors.New("API trust is unusable"), want: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := withdrawRoute(tt.publish, tt.err); got != tt.want {
				t.Fatalf("withdrawRoute(%v, %v) = %v, want %v", tt.publish, tt.err, got, tt.want)
			}
		})
	}
}
