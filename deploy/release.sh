#!/usr/bin/env bash
# Build the API image, push it to ECR and deploy it to the ECS Express Mode service
# (creating the service the first time). Settings come from deploy/aws.env.
#
#   deploy/release.sh
set -euo pipefail
cd "$(dirname "$0")/.."
[ -f deploy/aws.env ] || { echo "copy deploy/aws.env.example to deploy/aws.env and fill it in" >&2; exit 1; }
# shellcheck disable=SC1091
source deploy/aws.env
: "${REGION:?}" "${ACCOUNT:?}" "${SECRET_ARN:?}" "${SERVICE_NAME:=casttrace-api}"

REGISTRY="$ACCOUNT.dkr.ecr.$REGION.amazonaws.com"
TAG="$(date +%Y%m%d-%H%M%S)"
IMAGE="$REGISTRY/casttrace-api:$TAG"

echo "==> building and pushing $IMAGE"
aws ecr get-login-password --region "$REGION" | docker login --username AWS --password-stdin "$REGISTRY"
docker buildx build --platform linux/arm64 --build-arg VERSION="$TAG" -t "$IMAGE" --push .

CONTAINER="$(mktemp)"
trap 'rm -f "$CONTAINER"' EXIT
cat > "$CONTAINER" <<JSON
{
  "image": "$IMAGE",
  "containerPort": 8080,
  "environment": [{"name": "CASTTRACE_MIGRATE", "value": "false"}],
  "secrets": [
    {"name": "DATABASE_URL", "valueFrom": "$SECRET_ARN:DATABASE_URL::"},
    {"name": "CASTTRACE_API_KEYS", "valueFrom": "$SECRET_ARN:CASTTRACE_API_KEYS::"}
  ]
}
JSON

SERVICE_ARN="$(aws ecs list-services --cluster default --region "$REGION" \
  --query "serviceArns[?ends_with(@, '/$SERVICE_NAME')] | [0]" --output text 2>/dev/null || true)"

if [ -z "$SERVICE_ARN" ] || [ "$SERVICE_ARN" = "None" ]; then
  echo "==> creating Express Mode service $SERVICE_NAME"
  aws ecs create-express-gateway-service --region "$REGION" \
    --service-name "$SERVICE_NAME" \
    --execution-role-arn "arn:aws:iam::$ACCOUNT:role/ecsTaskExecutionRole" \
    --infrastructure-role-arn "arn:aws:iam::$ACCOUNT:role/ecsInfrastructureRoleForExpressServices" \
    --primary-container "file://$CONTAINER" \
    --cpu 256 --memory 512 --cpu-architecture ARM64 \
    --health-check-path /healthz \
    --scaling-target '{"minTaskCount":1,"maxTaskCount":4}' \
    --monitor-resources
  SERVICE_ARN="$(aws ecs list-services --cluster default --region "$REGION" \
    --query "serviceArns[?ends_with(@, '/$SERVICE_NAME')] | [0]" --output text)"
else
  echo "==> updating $SERVICE_ARN"
  aws ecs update-express-gateway-service --region "$REGION" \
    --service-arn "$SERVICE_ARN" \
    --primary-container "file://$CONTAINER" \
    --monitor-resources
fi

URL="$(aws ecs describe-express-gateway-service --region "$REGION" --service-arn "$SERVICE_ARN" \
  --query 'service.activeConfigurations[0].ingressPaths[0].endpoint' --output text)"
echo "==> deployed $TAG"
echo "    $URL"
echo "    curl -H \"Authorization: Bearer \$CASTTRACE_API_KEY\" https://${URL#https://}/v1/podcasts"
