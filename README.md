<p align="center">
  <img src="https://img.shields.io/badge/AWS-EKS-FF9900?logo=amazon-eks&logoColor=white" alt="Amazon EKS">
  <img src="https://img.shields.io/badge/Terraform-IaC-7B42BC?logo=terraform&logoColor=white" alt="Terraform">
  <img src="https://img.shields.io/badge/Istio-Service--Mesh-466BB0?logo=istio&logoColor=white" alt="Istio">
  <img src="https://img.shields.io/badge/License-MIT--0-green" alt="MIT-0">
</p>


# Envoy External Processor (ext_proc) for Istio

A gRPC-based external processor that integrates with the Istio ingress gateway via Envoy's `ext_proc` filter. It operates as a passthrough observer, capturing HTTP request/response headers and bodies for logging without modifying any traffic.

## Architecture

```
Client --> NLB --> Istio Ingress Gateway (Envoy) --> Backend Service
                            |
                            | gRPC stream (ext_proc)
                            v
                      ext-proc-server
                    (observes & logs)
```

- Envoy sends each HTTP request/response through a bidirectional gRPC stream to the ext_proc server
- The server captures all four phases: request headers, request body, response headers, response body
- At the end of each response, it emits a single consolidated log entry correlated by `x-request-id`
- No traffic is modified -- all headers and bodies pass through unchanged

## Project Structure

```
.
├── .github/
│   └── workflows/
│       └── security.yml        # Security scanning pipeline (SAST, containers, IaC)
├── app/                        # Application source code
│   ├── grpc_server.go          # ext_proc gRPC server (main application)
│   ├── Dockerfile              # Multi-stage build (golang -> alpine)
│   ├── go.mod                  # Go module dependencies
│   └── go.sum
├── images/                     # Documentation images
│   └── ext_proc.png            # Architecture diagram
├── kubernetes/                 # Kubernetes manifests
│   ├── deployment.yaml         # Deployment + Service for ext_proc server
│   ├── envoy-filter.yaml       # EnvoyFilter CR to wire ext_proc into Istio ingress
│   └── test-httpbin.yaml       # httpbin backend + Gateway/VirtualService for testing
├── terraform/                  # Infrastructure as Code (EKS + ECR)
│   ├── main.tf                 # EKS Auto Mode, VPC, ECR, Istio via Helm
│   ├── variables.tf            # Configurable inputs
│   ├── versions.tf             # Provider version constraints
│   └── outputs.tf              # Cluster and ECR outputs
├── .gitignore
└── README.md
```

## Prerequisites

- AWS CLI configured with appropriate permissions
- Terraform >= 1.3
- `kubectl` installed
- Docker with `buildx` support (for multi-arch builds)

## Quick Start

### 1. Deploy Infrastructure with Terraform

Terraform provisions the VPC, EKS cluster (Auto Mode), ECR repository, Istio (via Helm), and builds/pushes the Docker image.

```bash
cd terraform

terraform init
terraform plan
terraform apply
```

This takes ~15-20 minutes and creates:
- VPC with public/private subnets across 3 AZs
- EKS 1.35 cluster in Auto Mode (AWS manages node provisioning and scaling)
- ECR repository for the ext_proc container image
- Istio control plane (istio-base + istiod) via Helm
- Docker image built and pushed to ECR

### 2. Configure kubectl

```bash
$(terraform -chdir=terraform output -raw configure_kubectl)
```

### 3. Install Istio Ingress Gateway and Enable Sidecar Injection

These are done manually (not via Terraform) to avoid NLB cleanup issues during `terraform destroy`.

```bash
# Create the istio-ingress namespace
kubectl create namespace istio-ingress

# Install the Istio ingress gateway via Helm
helm install istio-ingress istio/gateway \
  --namespace istio-ingress \
  --version 1.29.1 \
  --set labels.istio=ingressgateway \
  --set "service.annotations.service\.beta\.kubernetes\.io/aws-load-balancer-type=external" \
  --set "service.annotations.service\.beta\.kubernetes\.io/aws-load-balancer-nlb-target-type=ip" \
  --set "service.annotations.service\.beta\.kubernetes\.io/aws-load-balancer-scheme=internet-facing" \
  --set "service.annotations.service\.beta\.kubernetes\.io/aws-load-balancer-attributes=load_balancing.cross_zone.enabled=true" \
  --set-string "service.annotations.service\.beta\.kubernetes\.io/aws-load-balancer-healthcheck-port=15021" \
  --set "service.annotations.service\.beta\.kubernetes\.io/aws-load-balancer-healthcheck-path=/healthz/ready" \
  --set "service.annotations.service\.beta\.kubernetes\.io/aws-load-balancer-healthcheck-protocol=HTTP" \
  --wait

# Enable sidecar injection on the default namespace
kubectl label namespace default istio-injection=enabled --overwrite
```

> **Note:** Wait approximately 3 minutes for the NLB to be provisioned and targets to become healthy before sending test traffic.

### 4. Deploy the ext_proc Server and EnvoyFilter

`kubernetes/deployment.yaml` ships with a placeholder image (`<ACCOUNT_ID>.dkr.ecr.<REGION>.amazonaws.com/ext-proc-filter:<TAG>`). Terraform already built and pushed the image to ECR in step 1, so grab the full URI from its `ecr_image` output and substitute it before applying:

```bash
EXT_PROC_IMAGE=$(terraform -chdir=terraform output -raw ecr_image)

# Render and apply (no in-place edits to the manifest)
sed "s|<ACCOUNT_ID>.dkr.ecr.<REGION>.amazonaws.com/ext-proc-filter:<TAG>|${EXT_PROC_IMAGE}|" \
  kubernetes/deployment.yaml | kubectl apply -f -

kubectl apply -f kubernetes/envoy-filter.yaml
```

> **Tip:** If you prefer to keep the image URI in the manifest, run the same `sed` with `-i` (`sed -i.bak ...` on macOS) — just don't commit the rendered result.

The EnvoyFilter does three things:
- Inserts the `ext_proc` HTTP filter before the router
- Increases the listener connection buffer to 5 MB for large payloads
- Adds a gRPC cluster (`ext_proc_cluster`) pointing to `ext-proc-service.default.svc.cluster.local:18080`

### 5. Deploy a Test Backend and Routing

```bash
kubectl apply -f kubernetes/test-httpbin.yaml
```

This creates:
- An httpbin Deployment and Service (echo backend)
- An Istio Gateway on port 80 accepting all hosts
- A VirtualService routing all traffic to httpbin

### 6. Test the Setup

```bash
export INGRESS_HOST=$(kubectl -n istio-ingress get svc istio-ingress \
  -o jsonpath='{.status.loadBalancer.ingress[0].hostname}')

curl -v http://$INGRESS_HOST/get

curl -v http://$INGRESS_HOST/post \
  -d '{"test": "data"}' -H "Content-Type: application/json"
```

Check the ext_proc server logs:

```bash
kubectl logs -l app=ext-proc-server -c ext-proc -f
```

You should see consolidated log entries like:

```
========== REQUEST/RESPONSE [x-request-id: abc-123] ==========
--- REQUEST HEADERS ---
  :method: POST
  :path: /post
  content-type: application/json
--- REQUEST BODY ---
{"test": "data"}
--- RESPONSE HEADERS ---
  :status: 200
  content-type: application/json
--- RESPONSE BODY ---
{ ... }
========== END [x-request-id: abc-123] ==========
```

## Terraform Variables

| Variable | Default | Description |
|----------|---------|-------------|
| `cluster_name` | `ext-proc-cluster` | Name of the EKS cluster |
| `region` | `us-east-1` | AWS region |
| `kubernetes_version` | `1.35` | EKS Kubernetes version |
| `vpc_cidr` | `10.0.0.0/16` | CIDR block for the VPC |
| `ecr_repository_name` | `ext-proc-filter` | ECR repository name |
| `docker_image_tag` | `latest` | Docker image tag pushed to ECR |
| `dockerfile_path` | `../app` | Path to the Dockerfile directory |

Override any variable:

```bash
terraform apply -var="cluster_name=my-cluster" -var="region=us-west-2"
```

## Configuration

### ext_proc Server

| Flag | Default | Description |
|------|---------|-------------|
| `--grpcport` | `:18080` | gRPC listen address |

### EnvoyFilter Settings (kubernetes/envoy-filter.yaml)

| Setting | Value | Description |
|---------|-------|-------------|
| `failure_mode_allow` | `false` | Fail closed -- requests rejected if ext_proc unavailable |
| `request_body_mode` | `STREAMED` | Stream request body in chunks |
| `response_body_mode` | `STREAMED` | Stream response body in chunks |
| `timeout` | `1s` | gRPC call timeout |
| `max_connections` | `1000` | Circuit breaker max connections |
| `connect_timeout` | `0.5s` | Upstream connection timeout |

## Troubleshooting

### Gateway selector mismatch

The Istio Gateway selector must match the label on the ingress gateway pod. Since we install the gateway with `--set labels.istio=ingressgateway`, the Gateway resource must use `istio: ingressgateway` (not `istio: ingress`). Verify:
```bash
# Check the pod label
kubectl get pods -n istio-ingress --show-labels | grep istio
# Check the Gateway selector
kubectl get gateway -A -o yaml | grep -A2 selector
```

### NLB targets unhealthy

EKS Auto Mode's load balancer controller health-checks on the service port by default. Istio's gateway doesn't respond to HTTP health checks on port 80/443. The fix is the `aws-load-balancer-healthcheck-port=15021` annotation which points to Istio's `/healthz/ready` endpoint.

### NLB connection timeout (targets healthy)

If targets are healthy but curl times out, the node security group may not allow inbound traffic on port 80. EKS Auto Mode manages security groups, but the NLB with IP targets needs an explicit inbound rule.

> ⚠️ **Warning — test only:** The command below uses `--cidr 0.0.0.0/0`, which exposes port 80 to the entire internet. Use this only for short-lived testing in non-production environments. For anything beyond a quick smoke test, scope the rule to your current public IP:
>
> ```bash
> aws ec2 authorize-security-group-ingress --group-id "$NODE_SG" --region us-east-1 \
>   --protocol tcp --port 80 --cidr "$(curl -s ifconfig.me)/32"
> ```
>
> For production, do not open port 80 directly — see the [Security Considerations](#security-considerations) section.

```bash
NODE_SG=$(aws eks describe-cluster --name ext-proc-cluster --region us-east-1 \
  --query 'cluster.resourcesVpcConfig.clusterSecurityGroupId' --output text)
aws ec2 authorize-security-group-ingress --group-id "$NODE_SG" --region us-east-1 \
  --protocol tcp --port 80 --cidr 0.0.0.0/0
```

### ext_proc pod is not receiving traffic

1. Verify the EnvoyFilter is applied in the correct namespace (`istio-ingress`):
   ```bash
   kubectl get envoyfilter -n istio-ingress
   ```

2. Check that the EnvoyFilter workload selector matches the pod label (`istio: ingressgateway`):
   ```bash
   kubectl get pods -n istio-ingress --show-labels
   ```

### Requests failing with 503

- Ensure a Gateway and VirtualService are deployed:
  ```bash
  kubectl get gateway,virtualservice -A
  ```
- If `failure_mode_allow` is `false`, the ext_proc server must be healthy. Check pod status and logs.

### DNS issue — the buildx container can't resolve any external hosts.
  ```bash
  docker buildx rm multiarch 2>/dev/null || true
  docker buildx create --name multiarch --driver docker-container --driver-opt network=host --use
 ```
Then restart Docker Desktop and retry with the multiarch builder. The core issue is the buildkit container inside Docker Desktop's VM can't resolve DNS — it's a Docker Desktop networking config problem, which fixes the DNS resolution

## Security Considerations

The Quick Start above is intentionally minimal so you can stand the system up and observe traffic end-to-end. Before using this in any environment beyond local testing, address the following:

### TLS termination

The Istio Gateway in `kubernetes/test-httpbin.yaml` listens on **HTTP/80 only**, and the NLB is provisioned without a TLS listener. All traffic — including request bodies captured by the ext_proc server — flows in plaintext over the public internet.

For production:
- Issue a certificate via ACM and attach it to the NLB, or terminate TLS at the Istio Gateway using a `credentialName` that references a TLS secret.
- Add an HTTPS server block (port 443) to the Gateway and either redirect HTTP → HTTPS or remove the HTTP listener entirely.
- If terminating at the gateway, use cert-manager (or an equivalent) to automate certificate rotation.

### Host restriction

The example Gateway accepts `hosts: ["*"]`, which means any `Host` header reaches the backend. Combined with an internet-facing NLB, this allows trivial host-header probing and makes the gateway answer for domains it shouldn't.

For production:
- Replace the wildcard with explicit hostnames you own (`api.example.com`, etc.).
- Pair this with DNS records that point only those hostnames at the NLB.
- Consider a separate `VirtualService` per host so routing rules are scoped and auditable.

### Web Application Firewall

There is no WAF in front of the NLB in this setup. Because NLB operates at L4, AWS WAF cannot be attached directly to it.

For production, choose one of:
- Front the NLB with **CloudFront + AWS WAF** (managed rule sets for common exploits, rate limiting, geo restrictions).
- Replace the NLB with an **ALB** (or add an ALB in front) and attach **AWS WAF** to the ALB.
- Run an in-cluster WAF (e.g., Coraza via an Envoy filter) if you need policy enforcement at the gateway itself.

### Additional hardening worth considering

- **Authentication / authorization** at the gateway (Istio `RequestAuthentication` + `AuthorizationPolicy`, OIDC, or mTLS for service-to-service).
- **Rate limiting** via Envoy's local or global rate limit filters.
- **Logging hygiene** — the ext_proc server logs full request and response bodies. Scrub or redact sensitive fields (auth headers, PII, payment data) before this runs against real traffic, and review log retention.
- **Network exposure** — prefer `aws-load-balancer-scheme=internal` unless the service is genuinely public, and lock node security groups to the load balancer rather than `0.0.0.0/0`.

## Cleanup

Remove resources in this order to ensure clean teardown:

```bash
# Step 1: Delete application resources
kubectl delete -f kubernetes/test-httpbin.yaml
kubectl delete -f kubernetes/envoy-filter.yaml
kubectl delete -f kubernetes/deployment.yaml

# Step 2: Delete the Istio ingress gateway (removes the NLB)
helm uninstall istio-ingress -n istio-ingress
kubectl delete namespace istio-ingress

# Step 3: Wait for the NLB to fully terminate (~60s)
sleep 60
# Verify NLB is gone
aws elbv2 describe-load-balancers --region us-east-1 \
  --query 'LoadBalancers[?contains(DNSName, `istioing`)]' --output text
# Should return empty

# Step 4: Terraform destroy (handles EKS, VPC, ECR, security groups, etc.)
cd terraform
terraform destroy --auto-approve
```

## Security

See [CONTRIBUTING](CONTRIBUTING.md#security-issue-notifications) for more information.

## License

This library is licensed under the MIT-0 License. See the LICENSE file.

## 🙌 Community
We welcome all individuals who are enthusiastic about Service Mesh and Istio patterns to become a part of this open source community. Your contributions and participation are invaluable to the success of this project.

Built with ❤️ at AWS.