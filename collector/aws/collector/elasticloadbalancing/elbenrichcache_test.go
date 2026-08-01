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

package elasticloadbalancing

import (
	"context"
	"fmt"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	ec2Types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2/types"
	"github.com/cloudrec/aws/collector/ec2"
)

func loadBalancerIn(vpcID string, groupIDs ...string) types.LoadBalancer {
	return types.LoadBalancer{
		LoadBalancerArn: aws.String("lb-" + vpcID),
		VpcId:           aws.String(vpcID),
		SecurityGroups:  groupIDs,
	}
}

func vpcDetail(vpcID string) ec2.VPCDetail {
	return ec2.VPCDetail{VPC: ec2Types.Vpc{VpcId: aws.String(vpcID)}}
}

func securityGroupDetail(groupID string) ec2.SecurityGroupDetail {
	return ec2.SecurityGroupDetail{
		SecurityGroup: ec2Types.SecurityGroup{GroupId: aws.String(groupID)},
	}
}

// The production shape this protects: many load balancers, few VPCs. 115 load
// balancers over 7 VPCs must cost 7 fetches, not 115.
func TestMemoizeVPCDetailsFetchesOncePerVPC(t *testing.T) {
	var fetched []string
	enrich := memoizeVPCDetails(func(_ context.Context, vpcID string) []ec2.VPCDetail {
		fetched = append(fetched, vpcID)
		return []ec2.VPCDetail{vpcDetail(vpcID)}
	})

	for i := 0; i < 115; i++ {
		vpcID := fmt.Sprintf("vpc-%d", i%7)
		got := enrich(context.Background(), loadBalancerIn(vpcID))
		if len(got) != 1 || aws.ToString(got[0].VPC.VpcId) != vpcID {
			t.Fatalf("load balancer %d got %+v, want detail for %s", i, got, vpcID)
		}
	}

	if len(fetched) != 7 {
		t.Errorf("fetch calls = %d, want 7 (one per distinct VPC)", len(fetched))
	}
}

// An empty result cannot be told apart from a failed call here, so it must not
// be cached: otherwise one failure nulls the field for every load balancer in
// that VPC for the rest of the run.
func TestMemoizeVPCDetailsDoesNotCacheEmptyResult(t *testing.T) {
	calls := 0
	enrich := memoizeVPCDetails(func(_ context.Context, _ string) []ec2.VPCDetail {
		calls++
		return nil
	})

	for i := 0; i < 3; i++ {
		if got := enrich(context.Background(), loadBalancerIn("vpc-0")); got != nil {
			t.Fatalf("got %+v, want nil", got)
		}
	}

	if calls != 3 {
		t.Errorf("fetch calls = %d, want 3 (empty results are retried, not cached)", calls)
	}
}

func TestMemoizeVPCDetailsSkipsLoadBalancerWithoutVPC(t *testing.T) {
	enrich := memoizeVPCDetails(func(_ context.Context, _ string) []ec2.VPCDetail {
		t.Fatal("fetch called for a load balancer with no VpcId")
		return nil
	})

	if got := enrich(context.Background(), types.LoadBalancer{}); got != nil {
		t.Errorf("got %+v, want nil", got)
	}
}

// Each security group is fetched once, and each fetch asks only for the groups
// that load balancer newly introduces.
func TestMemoizeSecurityGroupDetailsFetchesEachGroupOnce(t *testing.T) {
	var requested [][]string
	enrich := memoizeSecurityGroupDetails(func(_ context.Context, groupIDs []string) []ec2.SecurityGroupDetail {
		requested = append(requested, groupIDs)
		details := make([]ec2.SecurityGroupDetail, 0, len(groupIDs))
		for _, groupID := range groupIDs {
			details = append(details, securityGroupDetail(groupID))
		}
		return details
	})

	enrich(context.Background(), loadBalancerIn("vpc-0", "sg-a", "sg-b"))
	enrich(context.Background(), loadBalancerIn("vpc-0", "sg-b", "sg-c"))
	enrich(context.Background(), loadBalancerIn("vpc-0", "sg-a", "sg-c"))

	want := [][]string{{"sg-a", "sg-b"}, {"sg-c"}}
	if fmt.Sprint(requested) != fmt.Sprint(want) {
		t.Errorf("requested group ids = %v, want %v", requested, want)
	}
}

// The field must keep the order and multiplicity the load balancer declares,
// so a rule reading SecurityGroups[*] sees what it saw before caching.
func TestMemoizeSecurityGroupDetailsPreservesReferenceOrder(t *testing.T) {
	enrich := memoizeSecurityGroupDetails(func(_ context.Context, groupIDs []string) []ec2.SecurityGroupDetail {
		details := make([]ec2.SecurityGroupDetail, 0, len(groupIDs))
		for _, groupID := range groupIDs {
			details = append(details, securityGroupDetail(groupID))
		}
		return details
	})

	// Warm the cache in one order, then read back in another.
	enrich(context.Background(), loadBalancerIn("vpc-0", "sg-a", "sg-b", "sg-c"))
	got := enrich(context.Background(), loadBalancerIn("vpc-1", "sg-c", "sg-a"))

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
	enrich := memoizeSecurityGroupDetails(func(_ context.Context, groupIDs []string) []ec2.SecurityGroupDetail {
		calls++
		var details []ec2.SecurityGroupDetail
		for _, groupID := range groupIDs {
			if groupID == "sg-resolved" {
				details = append(details, securityGroupDetail(groupID))
			}
		}
		return details
	})

	for i := 0; i < 3; i++ {
		got := enrich(context.Background(), loadBalancerIn("vpc-0", "sg-resolved", "sg-missing"))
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

func TestMemoizeSecurityGroupDetailsSkipsLoadBalancerWithoutGroups(t *testing.T) {
	enrich := memoizeSecurityGroupDetails(func(_ context.Context, _ []string) []ec2.SecurityGroupDetail {
		t.Fatal("fetch called for a load balancer with no security groups")
		return nil
	})

	if got := enrich(context.Background(), loadBalancerIn("vpc-0")); got != nil {
		t.Errorf("got %+v, want nil", got)
	}
}
