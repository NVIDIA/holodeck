/*
 * Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package aws

import (
	"context"
	"errors"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/smithy-go"
)

// TerminateInstances terminates the instances in ids and skips their guest
// OS shutdown, which can take several minutes. EC2 refuses that option on
// Xen instance types, and one such instance fails the whole request without
// naming it, so TerminateInstances then sends the same ids once more without
// the option. Terminating an instance twice is not an error in EC2. The
// error of the last request is returned as it is.
func TerminateInstances(ctx context.Context, client EC2Client, ids []string) error {
	_, err := client.TerminateInstances(ctx, &ec2.TerminateInstancesInput{
		InstanceIds:    ids,
		SkipOsShutdown: new(true),
	})
	if skipOsShutdownUnsupported(err) {
		_, err = client.TerminateInstances(ctx, &ec2.TerminateInstancesInput{InstanceIds: ids})
	}
	return err
}

// skipOsShutdownUnsupported reports whether err is EC2 refusing
// SkipOsShutdown for an instance type: "OperationNotPermitted:
// SkipOsShutdown is not supported on Xen instance types." The code alone
// does not tell, because termination protection returns it too.
func skipOsShutdownUnsupported(err error) bool {
	var apiErr smithy.APIError
	return errors.As(err, &apiErr) && apiErr.ErrorCode() == "OperationNotPermitted" &&
		strings.Contains(apiErr.ErrorMessage(), "SkipOsShutdown is not supported")
}
