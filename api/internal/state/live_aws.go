// SPDX-License-Identifier: AGPL-3.0-or-later
package state

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Live lookup of a resource in AWS through Cloud Control API GetResource.
// The result is Cloud Control's view of the resource (CloudFormation-schema
// properties), not the raw per-service Describe* response.

// cloudControlTypes maps Terraform AWS resource types to Cloud Control type
// names. A Terraform type absent here is reported as unsupported rather than
// guessed. The Terraform "id" must also be the Cloud Control primary identifier
// for the type; every entry below is one where that holds.
var cloudControlTypes = map[string]string{
	"aws_s3_bucket":             "AWS::S3::Bucket",
	"aws_instance":              "AWS::EC2::Instance",
	"aws_vpc":                   "AWS::EC2::VPC",
	"aws_subnet":                "AWS::EC2::Subnet",
	"aws_security_group":        "AWS::EC2::SecurityGroup",
	"aws_internet_gateway":      "AWS::EC2::InternetGateway",
	"aws_route_table":           "AWS::EC2::RouteTable",
	"aws_nat_gateway":           "AWS::EC2::NatGateway",
	"aws_ebs_volume":            "AWS::EC2::Volume",
	"aws_lambda_function":       "AWS::Lambda::Function",
	"aws_sqs_queue":             "AWS::SQS::Queue",
	"aws_sns_topic":             "AWS::SNS::Topic",
	"aws_dynamodb_table":        "AWS::DynamoDB::Table",
	"aws_iam_role":              "AWS::IAM::Role",
	"aws_iam_policy":            "AWS::IAM::ManagedPolicy",
	"aws_kms_key":               "AWS::KMS::Key",
	"aws_cloudwatch_log_group":  "AWS::Logs::LogGroup",
	"aws_ecr_repository":        "AWS::ECR::Repository",
	"aws_ecs_cluster":           "AWS::ECS::Cluster",
	"aws_efs_file_system":       "AWS::EFS::FileSystem",
	"aws_secretsmanager_secret": "AWS::SecretsManager::Secret",
	"aws_db_instance":           "AWS::RDS::DBInstance",
	"aws_eks_cluster":           "AWS::EKS::Cluster",
}

var (
	errLiveUnsupportedType = errors.New("live lookup is not supported for this resource type")
	errLiveNoIdentifier    = errors.New("resource has no id in state")
	errLiveNoCredentials   = errors.New("stack has no static AWS credentials (AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY) in its environment")
	errLiveNoRegion        = errors.New("stack has no AWS_REGION or AWS_DEFAULT_REGION in its environment")
)

// resourceIdentity returns the Terraform type and the "id" attribute of one
// instance of the addressed resource, read from the unredacted state. index is
// the instance's index_key as a string; "" selects the first instance.
func resourceIdentity(stateJSON []byte, address, mode, index string) (rtype, id string, err error) {
	var st struct {
		Resources []struct {
			Module    string `json:"module"`
			Mode      string `json:"mode"`
			Type      string `json:"type"`
			Name      string `json:"name"`
			Instances []struct {
				IndexKey   any            `json:"index_key"`
				Attributes map[string]any `json:"attributes"`
			} `json:"instances"`
		} `json:"resources"`
	}
	if err := json.Unmarshal(stateJSON, &st); err != nil {
		return "", "", err
	}
	for _, r := range st.Resources {
		if resourceAddress(r.Module, r.Type, r.Name) != address {
			continue
		}
		if mode != "" && r.Mode != mode {
			continue
		}
		for _, inst := range r.Instances {
			if index != "" && fmt.Sprint(inst.IndexKey) != index {
				continue
			}
			s, _ := inst.Attributes["id"].(string)
			if s == "" {
				return r.Type, "", errLiveNoIdentifier
			}
			return r.Type, s, nil
		}
	}
	return "", "", errResourceNotFound
}

// awsFromEnv extracts credentials and region from KEY=VALUE strings.
func awsFromEnv(env []string) (awsCreds, string, error) {
	m := map[string]string{}
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			m[k] = v
		}
	}
	c := awsCreds{
		AccessKeyID:     m["AWS_ACCESS_KEY_ID"],
		SecretAccessKey: m["AWS_SECRET_ACCESS_KEY"],
		SessionToken:    m["AWS_SESSION_TOKEN"],
	}
	if c.AccessKeyID == "" || c.SecretAccessKey == "" {
		return awsCreds{}, "", fmt.Errorf("%w; missing: %s; AWS_* names found in the stack's environment: %s",
			errLiveNoCredentials, missingNames(m), awsNames(m))
	}
	region := m["AWS_REGION"]
	if region == "" {
		region = m["AWS_DEFAULT_REGION"]
	}
	if region == "" {
		return awsCreds{}, "", errLiveNoRegion
	}
	return c, region, nil
}

// liveFetcher fetches one resource from AWS. Replaced in tests.
type liveFetcher func(ctx context.Context, c awsCreds, region, cfnType, identifier string) (json.RawMessage, error)

// cloudControlEndpoint is overridden in tests.
var cloudControlEndpoint = func(region string) string {
	return "https://cloudcontrolapi." + region + ".amazonaws.com/"
}

// awsAPIError carries an AWS error message that is safe to show the caller.
type awsAPIError struct {
	Status  int
	Code    string
	Message string
}

func (e *awsAPIError) Error() string { return e.Code + ": " + e.Message }

func cloudControlGet(ctx context.Context, c awsCreds, region, cfnType, identifier string) (json.RawMessage, error) {
	body, _ := json.Marshal(map[string]string{"TypeName": cfnType, "Identifier": identifier})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cloudControlEndpoint(region), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-amz-json-1.0")
	req.Header.Set("X-Amz-Target", "CloudApiService.GetResource")
	signV4(req, body, c, region, "cloudcontrolapi", time.Now())

	client := &http.Client{Timeout: 20 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Type    string `json:"__type"`
			Message string `json:"message"`
			Msg     string `json:"Message"`
		}
		_ = json.Unmarshal(raw, &e)
		code := e.Type
		if i := strings.LastIndex(code, "#"); i >= 0 {
			code = code[i+1:]
		}
		msg := e.Message
		if msg == "" {
			msg = e.Msg
		}
		return nil, &awsAPIError{Status: resp.StatusCode, Code: code, Message: msg}
	}
	var out struct {
		ResourceDescription struct {
			Properties string `json:"Properties"`
		} `json:"ResourceDescription"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	props := out.ResourceDescription.Properties
	if !json.Valid([]byte(props)) {
		return nil, errors.New("Cloud Control returned non-JSON properties")
	}
	return json.RawMessage(props), nil
}

// missingNames lists which of the two required credential variables are unset
// or empty. Names only, never values.
func missingNames(m map[string]string) string {
	var out []string
	for _, k := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY"} {
		if m[k] == "" {
			out = append(out, k)
		}
	}
	return strings.Join(out, ", ")
}

// awsNames lists the AWS_-prefixed variable names present, sorted. Names only.
func awsNames(m map[string]string) string {
	var out []string
	for k := range m {
		if strings.HasPrefix(k, "AWS_") {
			out = append(out, strconv.Quote(k))
		}
	}
	if len(out) == 0 {
		return "none"
	}
	sort.Strings(out)
	return strings.Join(out, ", ")
}
