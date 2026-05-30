#!/usr/bin/env bash
set -euo pipefail

###############################################################################
# Cleanup script — run this instead of terraform destroy directly
#
# Usage: ./scripts/cleanup.sh
#   Override: CLUSTER_NAME=my-cluster AWS_REGION=us-west-2 ./scripts/cleanup.sh
###############################################################################

CLUSTER_NAME="${CLUSTER_NAME:-ext-proc-cluster}"
AWS_REGION="${AWS_REGION:-us-east-1}"
TF_DIR="${TF_DIR:-$(dirname "$0")/../terraform}"

info()  { printf "\033[1;34m[INFO]\033[0m  %s\n" "$*"; }
ok()    { printf "\033[1;32m[OK]\033[0m    %s\n" "$*"; }

info "Configuring kubectl..."
aws eks update-kubeconfig --name "$CLUSTER_NAME" --region "$AWS_REGION" 2>/dev/null || true

info "Step 1: Deleting application resources..."
kubectl delete -f "$(dirname "$0")/../kubernetes/" --ignore-not-found --timeout=60s 2>/dev/null || true

info "Step 2: Uninstalling Istio ingress gateway..."
helm uninstall istio-ingress -n istio-ingress 2>/dev/null || true
kubectl delete namespace istio-ingress --ignore-not-found --timeout=60s 2>/dev/null || true

info "Step 3: Waiting 60s for NLB to terminate..."
sleep 60

info "Step 4: Deleting VPC endpoints (GuardDuty/EKS Auto Mode)..."
VPC_ID=$(aws ec2 describe-vpcs --region "$AWS_REGION" \
  --filters "Name=tag:Name,Values=$CLUSTER_NAME" \
  --query 'Vpcs[0].VpcId' --output text 2>/dev/null || echo "None")

if [ -n "$VPC_ID" ] && [ "$VPC_ID" != "None" ]; then
  VPCE_IDS=$(aws ec2 describe-vpc-endpoints --region "$AWS_REGION" \
    --filters "Name=vpc-id,Values=$VPC_ID" \
    --query 'VpcEndpoints[].VpcEndpointId' --output text 2>/dev/null || echo "")
  if [ -n "$VPCE_IDS" ]; then
    info "  Deleting: $VPCE_IDS"
    aws ec2 delete-vpc-endpoints --vpc-endpoint-ids $VPCE_IDS --region "$AWS_REGION" 2>/dev/null || true
    info "  Waiting 60s for endpoint ENIs to detach..."
    sleep 60
  fi

  # Delete GuardDuty-managed security groups
  for SG in $(aws ec2 describe-security-groups --region "$AWS_REGION" \
    --filters "Name=vpc-id,Values=$VPC_ID" \
    --query 'SecurityGroups[?GroupName!=`default`].GroupId' --output text 2>/dev/null); do
    info "  Deleting security group: $SG"
    aws ec2 delete-security-group --group-id "$SG" --region "$AWS_REGION" 2>/dev/null || true
  done
fi

info "Step 5: Running terraform destroy..."
terraform -chdir="$TF_DIR" destroy --auto-approve

ok "Cleanup complete!"
