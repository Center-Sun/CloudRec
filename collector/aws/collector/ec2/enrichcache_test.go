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
	"fmt"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
)

func vpcDetail(vpcID string) VPCDetail {
	return VPCDetail{VPC: types.Vpc{VpcId: aws.String(vpcID)}}
}

func securityGroupDetail(groupID string) SecurityGroupDetail {
	return SecurityGroupDetail{SecurityGroup: types.SecurityGroup{GroupId: aws.String(groupID)}}
}

func securityGroupDetailsFor(groupIDs []string) []SecurityGroupDetail {
	details := make([]SecurityGroupDetail, 0, len(groupIDs))
	for _, groupID := range groupIDs {
		details = append(details, securityGroupDetail(groupID))
	}
	return details
}

// The production shape this protects: many items, few VPCs. 115 load balancers
// over 7 VPCs must cost 7 fetches, not 115.
func TestMemoizeVPCDetailsFetchesOncePerVPC(t *testing.T) {
	var fetched []string
	lookup := MemoizeVPCDetails(func(_ context.Context, vpcID string) []VPCDetail {
		fetched = append(fetched, vpcID)
		return []VPCDetail{vpcDetail(vpcID)}
	})

	for i := 0; i < 115; i++ {
		vpcID := fmt.Sprintf("vpc-%d", i%7)
		got := lookup(context.Background(), vpcID)
		if len(got) != 1 || aws.ToString(got[0].VPC.VpcId) != vpcID {
			t.Fatalf("item %d got %+v, want detail for %s", i, got, vpcID)
		}
	}

	if len(fetched) != 7 {
		t.Errorf("fetch calls = %d, want 7 (one per distinct VPC)", len(fetched))
	}
}

// An empty result cannot be told apart from a failed call here, so it must not
// be cached: otherwise one failure nulls the field for every item in that VPC
// for the rest of the run.
func TestMemoizeVPCDetailsDoesNotCacheEmptyResult(t *testing.T) {
	calls := 0
	lookup := MemoizeVPCDetails(func(_ context.Context, _ string) []VPCDetail {
		calls++
		return nil
	})

	for i := 0; i < 3; i++ {
		if got := lookup(context.Background(), "vpc-0"); got != nil {
			t.Fatalf("got %+v, want nil", got)
		}
	}

	if calls != 3 {
		t.Errorf("fetch calls = %d, want 3 (empty results are retried, not cached)", calls)
	}
}

func TestMemoizeVPCDetailsSkipsEmptyVPCID(t *testing.T) {
	lookup := MemoizeVPCDetails(func(_ context.Context, _ string) []VPCDetail {
		t.Fatal("fetch called for an item with no VPC id")
		return nil
	})

	if got := lookup(context.Background(), ""); got != nil {
		t.Errorf("got %+v, want nil", got)
	}
}

// Each security group is fetched once, and each fetch asks only for the groups
// the caller newly introduces.
func TestMemoizeSecurityGroupDetailsFetchesEachGroupOnce(t *testing.T) {
	var requested [][]string
	lookup := MemoizeSecurityGroupDetails(func(_ context.Context, groupIDs []string) []SecurityGroupDetail {
		requested = append(requested, groupIDs)
		return securityGroupDetailsFor(groupIDs)
	})

	lookup(context.Background(), []string{"sg-a", "sg-b"})
	lookup(context.Background(), []string{"sg-b", "sg-c"})
	lookup(context.Background(), []string{"sg-a", "sg-c"})

	want := [][]string{{"sg-a", "sg-b"}, {"sg-c"}}
	if fmt.Sprint(requested) != fmt.Sprint(want) {
		t.Errorf("requested group ids = %v, want %v", requested, want)
	}
}

// The field must keep the order and multiplicity the item declares, so a rule
// reading SecurityGroups[*] sees what it saw before caching.
func TestMemoizeSecurityGroupDetailsPreservesReferenceOrder(t *testing.T) {
	lookup := MemoizeSecurityGroupDetails(func(_ context.Context, groupIDs []string) []SecurityGroupDetail {
		return securityGroupDetailsFor(groupIDs)
	})

	// Warm the cache in one order, then read back in another.
	lookup(context.Background(), []string{"sg-a", "sg-b", "sg-c"})
	got := lookup(context.Background(), []string{"sg-c", "sg-a"})

	if len(got) != 2 {
		t.Fatalf("detail count = %d, want 2", len(got))
	}
	if id := aws.ToString(got[0].SecurityGroup.GroupId); id != "sg-c" {
		t.Errorf("first group = %s, want sg-c", id)
	}
	if id := aws.ToString(got[1].SecurityGroup.GroupId); id != "sg-a" {
		t.Errorf("second group = %s, want sg-a", id)
	}
}

// A group the fetch never returns must not be cached as absent, and must not
// appear as a zero-valued entry that a rule would read as an empty ruleset.
func TestMemoizeSecurityGroupDetailsRetriesUnresolvedGroup(t *testing.T) {
	calls := 0
	lookup := MemoizeSecurityGroupDetails(func(_ context.Context, groupIDs []string) []SecurityGroupDetail {
		calls++
		var details []SecurityGroupDetail
		for _, groupID := range groupIDs {
			if groupID == "sg-resolved" {
				details = append(details, securityGroupDetail(groupID))
			}
		}
		return details
	})

	for i := 0; i < 3; i++ {
		got := lookup(context.Background(), []string{"sg-resolved", "sg-missing"})
		if len(got) != 1 {
			t.Fatalf("iteration %d detail count = %d, want 1", i, len(got))
		}
		if id := aws.ToString(got[0].SecurityGroup.GroupId); id != "sg-resolved" {
			t.Fatalf("iteration %d group = %s, want sg-resolved", i, id)
		}
	}

	// sg-resolved is cached after the first call; sg-missing keeps being asked for.
	if calls != 3 {
		t.Errorf("fetch calls = %d, want 3 (unresolved group is retried)", calls)
	}
}

func TestMemoizeSecurityGroupDetailsSkipsEmptyGroupList(t *testing.T) {
	lookup := MemoizeSecurityGroupDetails(func(_ context.Context, _ []string) []SecurityGroupDetail {
		t.Fatal("fetch called for an item with no security groups")
		return nil
	})

	if got := lookup(context.Background(), nil); got != nil {
		t.Errorf("got %+v, want nil", got)
	}
}

// The callers today enrich on a single producer goroutine, but parallelising the
// enrich is the obvious next move against the deadline these caches exist to
// avoid, and an unsynchronised map would surface there as a race rather than a
// test failure. Run with -race.
func TestMemoizersAreSafeForConcurrentUse(t *testing.T) {
	vpcs := MemoizeVPCDetails(func(_ context.Context, vpcID string) []VPCDetail {
		return []VPCDetail{vpcDetail(vpcID)}
	})
	groups := MemoizeSecurityGroupDetails(func(_ context.Context, groupIDs []string) []SecurityGroupDetail {
		return securityGroupDetailsFor(groupIDs)
	})

	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if got := vpcs(context.Background(), fmt.Sprintf("vpc-%d", i%4)); len(got) != 1 {
				t.Errorf("vpc lookup returned %d details, want 1", len(got))
			}
			if got := groups(context.Background(), []string{fmt.Sprintf("sg-%d", i%5)}); len(got) != 1 {
				t.Errorf("group lookup returned %d details, want 1", len(got))
			}
		}(i)
	}
	wg.Wait()
}
