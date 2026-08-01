// Licensed to the Apache Software Foundation (ASF) under one or more
// contributor license agreements.  See the NOTICE file distributed with
// this work for additional information regarding copyright ownership.
// The ASF licenses this file to You under the Apache License, Version 2.0
// (the "License"); you may not use this file except in compliance with
// the License.  You may obtain a copy of the License at
//
//  http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package ec2

import (
	"context"
	"sync"
)

// Several collectors enrich each item they stream with the VPC or the security
// groups it references, and both are shared by many items. Fetching them per
// item is the difference between a few dozen API calls and several hundred.
//
// One production region held 115 load balancers across 7 distinct VPCs with 191
// security group references, and 185 EC2 instances with 264 references resolving
// to a few dozen distinct groups. The per-region collection context in core-sdk
// schema/platform.go expires after 240s; the uncached call volume exceeded it,
// and past the deadline every remaining call fails at once and the item is
// persisted with a null field that a rule cannot tell apart from a resource
// which allows no ingress. Deduplicating brought the load balancer region from
// roughly 766 calls to 276 and its null count from 51 to zero.
//
// Both helpers take the fetch as a parameter so a caller can supply the client
// it already holds, and so the caching behaviour is testable without one.
//
// Scope: a memoizer is created per collection run — one account and region — and
// dropped when that run returns. A process-wide cache would serve stale security
// group rules across rounds, and for a field exposure rules read, stale is worse
// than slow.
//
// Empty results are not cached. An empty result is either a genuine absence or a
// failed call, and the two are indistinguishable at this layer; refetching costs
// little because in the failure case the deadline has already expired and the
// retry returns immediately, whereas caching the emptiness would let one blip
// null out the field for every item sharing that VPC or group.

// MemoizeVPCDetails returns a lookup that calls fetch at most once per VPC id.
func MemoizeVPCDetails(fetch func(context.Context, string) []VPCDetail) func(context.Context, string) []VPCDetail {
	var mu sync.Mutex
	cache := make(map[string][]VPCDetail)

	return func(ctx context.Context, vpcID string) []VPCDetail {
		if vpcID == "" {
			return nil
		}

		mu.Lock()
		cached, ok := cache[vpcID]
		mu.Unlock()
		if ok {
			return cached
		}

		details := fetch(ctx, vpcID)
		if len(details) == 0 {
			return nil
		}

		mu.Lock()
		cache[vpcID] = details
		mu.Unlock()
		return details
	}
}

// MemoizeSecurityGroupDetails returns a lookup that calls fetch at most once per
// security group id, asking only for the ids it has not already resolved.
// Results come back in the order the caller lists them, so the persisted shape
// is unchanged; ids that did not resolve are absent rather than zero-valued.
func MemoizeSecurityGroupDetails(fetch func(context.Context, []string) []SecurityGroupDetail) func(context.Context, []string) []SecurityGroupDetail {
	var mu sync.Mutex
	cache := make(map[string]SecurityGroupDetail)

	return func(ctx context.Context, groupIDs []string) []SecurityGroupDetail {
		if len(groupIDs) == 0 {
			return nil
		}

		mu.Lock()
		var missing []string
		for _, groupID := range groupIDs {
			if _, ok := cache[groupID]; !ok {
				missing = append(missing, groupID)
			}
		}
		mu.Unlock()

		if len(missing) > 0 {
			for _, detail := range fetch(ctx, missing) {
				if detail.SecurityGroup.GroupId == nil {
					continue
				}
				mu.Lock()
				cache[*detail.SecurityGroup.GroupId] = detail
				mu.Unlock()
			}
		}

		details := make([]SecurityGroupDetail, 0, len(groupIDs))
		mu.Lock()
		for _, groupID := range groupIDs {
			if detail, ok := cache[groupID]; ok {
				details = append(details, detail)
			}
		}
		mu.Unlock()
		if len(details) == 0 {
			return nil
		}
		return details
	}
}
