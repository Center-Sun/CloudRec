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

package collector

import (
	"context"
	"testing"

	"github.com/aws/smithy-go/logging"
	"github.com/core-sdk/constant"
)

// credentialScopeCtx builds a context carrying the account and region fields
// firstCredentialScopeReport keys on.
func credentialScopeCtx(account, region string) context.Context {
	ctx := context.WithValue(context.Background(), constant.CloudAccountId, account)
	return context.WithValue(ctx, constant.RegionId, region)
}

// The message shape is the one a global-partition credential gets from a China
// region: 20728 of these landed in a single production round.
const invalidTokenMessage = "request failed with unretryable error https response error " +
	"StatusCode: 403, RequestID: 7ee32fd6, api error InvalidClientTokenId: " +
	"The security token included in the request is invalid."

func TestCredentialScopeErrorCodeRecognisesPartitionMismatch(t *testing.T) {
	code, ok := credentialScopeErrorCode(invalidTokenMessage)
	if !ok {
		t.Fatal("InvalidClientTokenId not recognised as a credential-scope error")
	}
	if code != "InvalidClientTokenId" {
		t.Errorf("code = %q, want InvalidClientTokenId", code)
	}
}

// Throttling and deadline messages must stay unsuppressed: they are the signal
// the SDK logger was wired up for in the first place.
func TestCredentialScopeErrorCodeIgnoresRetryableFailures(t *testing.T) {
	for _, msg := range []string{
		"retrying request EC2/DescribeSecurityGroups, attempt 2",
		"max retry attempts exhausted, max 3",
		"operation error EC2: DescribeSecurityGroups, context deadline exceeded",
		"api error Throttling: Rate exceeded",
	} {
		if _, ok := credentialScopeErrorCode(msg); ok {
			t.Errorf("%q was classified as a credential-scope error", msg)
		}
	}
}

func TestFirstCredentialScopeReportReportsOncePerAccountRegionCode(t *testing.T) {
	ctx := credentialScopeCtx("acct-once", "cn-north-1")

	if !firstCredentialScopeReport(ctx, "InvalidClientTokenId") {
		t.Fatal("first occurrence should be reported")
	}
	for i := 0; i < 5; i++ {
		if firstCredentialScopeReport(ctx, "InvalidClientTokenId") {
			t.Fatalf("occurrence %d was reported again; the condition is static", i+2)
		}
	}
}

func TestFirstCredentialScopeReportSeparatesRegionsAccountsAndCodes(t *testing.T) {
	base := credentialScopeCtx("acct-split", "cn-north-1")
	if !firstCredentialScopeReport(base, "InvalidClientTokenId") {
		t.Fatal("first occurrence should be reported")
	}

	// A different region, account, or code is a distinct fact worth one line.
	for name, args := range map[string]struct {
		ctx  context.Context
		code string
	}{
		"other region":  {credentialScopeCtx("acct-split", "cn-northwest-1"), "InvalidClientTokenId"},
		"other account": {credentialScopeCtx("acct-split-2", "cn-north-1"), "InvalidClientTokenId"},
		"other code":    {base, "AuthFailure"},
	} {
		if !firstCredentialScopeReport(args.ctx, args.code) {
			t.Errorf("%s was suppressed, want reported", name)
		}
	}
}

func TestBuildConfigWiresSDKLoggerIntoCollectorLogger(t *testing.T) {
	cfg, err := buildConfigWithRegion("us-east-1", "ak", "sk")
	if err != nil {
		t.Fatalf("buildConfigWithRegion: %v", err)
	}

	if cfg.Logger == nil {
		t.Fatal("cfg.Logger is nil; SDK diagnostics would go nowhere")
	}
	if _, ok := cfg.Logger.(awsSDKLogger); !ok {
		t.Fatalf("cfg.Logger is %T, want awsSDKLogger; a logger writing to a "+
			"buffer nobody reads discards every retry diagnostic", cfg.Logger)
	}
	// WithContext is what carries account / region / trace fields onto each line.
	if _, ok := cfg.Logger.(logging.ContextLogger); !ok {
		t.Error("logger does not implement logging.ContextLogger")
	}
}

func TestAWSClientLogModeDefaultsToRetriesOnly(t *testing.T) {
	mode := awsClientLogMode()

	if !mode.IsRetries() {
		t.Error("LogRetries must stay on: it is the signal that separates API " +
			"throttling from an expiring collection deadline")
	}
	// Request logs include the SigV4 Authorization header, whose credential
	// scope embeds the access key id. Keep it opt-in.
	if mode.IsRequest() {
		t.Error("LogRequest must be off unless AWS_COLLECTOR_LOG_REQUESTS=true")
	}
}

func TestAWSClientLogModeRequestOptIn(t *testing.T) {
	t.Setenv("AWS_COLLECTOR_LOG_REQUESTS", "TRUE")

	mode := awsClientLogMode()
	if !mode.IsRequest() {
		t.Error("AWS_COLLECTOR_LOG_REQUESTS=TRUE should enable LogRequest")
	}
	if !mode.IsRetries() {
		t.Error("opting into request logs must not drop retry logs")
	}
}
