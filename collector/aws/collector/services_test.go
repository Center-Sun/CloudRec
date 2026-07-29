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
	"testing"

	"github.com/aws/smithy-go/logging"
)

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
