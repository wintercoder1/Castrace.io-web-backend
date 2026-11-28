# CastTrace API

A small Go server that serves CastTrace transcripts from PostgreSQL:

- the list of podcasts,
- each podcast's transcribed episodes,
- each episode's transcript, with timestamps and speaker names.

One binary does three jobs:

```
casttrace serve                              run the HTTP API
casttrace ingest --data PodcastData [--show NAME,...]   load/refresh PodcastData into Postgres
casttrace migrate                            create/upgrade the tables
```

Postgres is the source of truth for the API, and `ingest` is how data gets there. Ingest reads the same `PodcastData` folder the pipeline writes:

- `<Show>/catalog_all.json`
- `<Show>/audio_pipeline/metadata/NNNN.json` (CastTrace transcripts with named speakers)
- `<Show>/metadata/NNNN.json` (publisher and Whisper transcripts)

Ingest is safe to re-run:

- Unchanged episodes are not rewritten.
- A transcript is only sent when its content hash changed.
- A full re-run of all 15 shows takes about 6 seconds.

New shows appear automatically. The podcast list is a table, so it grows as you add shows.

## The API

Every `/v1` request needs an API key, sent as `Authorization: Bearer <key>` or `X-API-Key: <key>`. Responses are JSON (gzip when asked), and errors look like `{"error":{"code":"…","message":"…"}}`.

| Endpoint | Returns |
|---|---|
| `GET /v1/podcasts` | podcasts that have transcripts (`?all=true`: every podcast) |
| `GET /v1/podcasts/{podcast}` | one podcast with episode and transcript counts |
| `GET /v1/podcasts/{podcast}/episodes` | transcribed episodes, newest first. Optional: `?limit=50` (max 500), `&offset=0`, `&order=oldest`, `&all=true` (also episodes without a transcript) |
| `GET /v1/podcasts/{podcast}/episodes/{episode}` | one episode; `{episode}` is its `id` or its `number` |
| `GET /v1/podcasts/{podcast}/episodes/{episode}/transcript` | the transcript. `?format=json` (default), `text` or `vtt` (WebVTT subtitles with `<v Speaker>` tags); `?source=official` picks a specific transcript when an episode has several |
| `GET /healthz` · `GET /readyz` | process up · database reachable (no key needed) |

```bash
curl -H "Authorization: Bearer $CASTTRACE_API_KEY" https://API/v1/podcasts
```
```json
{"podcasts":[{"slug":"all_in","title":"All-In with Chamath, Jason, Sacks & Friedberg",
  "episodes":444,"transcribed_episodes":444,"latest_transcribed_episode_at":"2026-11-10T23:03:00Z"}, …]}
```

```bash
curl -H "Authorization: Bearer $CASTTRACE_API_KEY" "https://API/v1/podcasts/all_in/episodes?limit=1"
```
```json
{"podcast":{"slug":"all_in","title":"All-In with Chamath, Jason, Sacks & Friedberg"},
 "total":444,"limit":1,"offset":0,"next_offset":1,
 "episodes":[{"id":"f675be3b9b6786730fab","number":1,"title":"Freedom vs. Safety: Axon CEO Rick Smith on the Future of Policing",
   "published_at":"2026-11-10T23:03:00Z","episode_url":"…","audio_url":"…",
   "transcript_source":"audio_pipeline","transcript_sources":["audio_pipeline"],
   "speakers":["Rick Smith","David Friedberg"],"segment_count":121,"word_count":10953,"duration_seconds":3331.029}]}
```

```bash
curl -H "Authorization: Bearer $CASTTRACE_API_KEY" https://API/v1/podcasts/all_in/episodes/f675be3b9b6786730fab/transcript
```
```json
{"podcast":{…},"episode":{…},
 "transcript":{"source":"audio_pipeline","segment_count":249,"word_count":16355,"duration_seconds":5523.589,"updated_at":"…",
   "speakers":[{"label":"SPEAKER_04","name":"Jason Calacanis","seconds":1425,"named_by":"voice_match","score":1}, …],
   "segments":[{"start":0.16,"end":38.052,"speaker":"Jason Calacanis","speaker_label":"SPEAKER_04","text":"All right, everybody, welcome back…"},
               {"start":38.052,"end":39.434,"speaker":"David Sacks","speaker_label":"SPEAKER_00","text":"DEI is back is what you're saying."}, …],
   "provenance":{…}}}
```

Notes:

- **Episode `id` vs `number`.** An episode's `id` comes from its feed GUID and never changes, so apps should store `id`. `number` is CastTrace's file number. If episodes are ever renumbered, re-running ingest updates `number` in place and every `id` stays the same.
- **`speaker`** is the speaker's name. It is `null` when the voice wasn't identified; `speaker_label` still tells unknown voices apart.
- **Transcript preference.** When an episode has several transcripts, the API serves CastTrace's own (`audio_pipeline`) first, then `official`, then the others.
- **Caching.** Transcript responses carry an `ETag`; send it back as `If-None-Match` to get `304 Not Modified`.

## Run it locally

You need Go 1.24 or newer and a PostgreSQL. One way to get Postgres: `docker run -d -p 5432:5432 -e POSTGRES_PASSWORD=dev postgres:17`.

```bash
cd CastTraceAPI
go mod tidy          # first time only: fetches the pgx Postgres driver and writes go.sum
export DATABASE_URL="postgres://postgres:dev@localhost:5432/postgres?sslmode=disable"
go run ./cmd/casttrace ingest --data ../PodcastData
CASTTRACE_API_KEYS=dev-key go run ./cmd/casttrace serve
curl -H "Authorization: Bearer dev-key" localhost:8080/v1/podcasts
```

### Tests

The database tests need a PostgreSQL that accepts the `postgres` user without a password on `127.0.0.1` (trust auth), for example:

```bash
docker run -d -p 55432:5432 -e POSTGRES_HOST_AUTH_METHOD=trust postgres:17
CASTTRACE_TEST_PG=127.0.0.1:55432 go test ./...
```

Each test makes its own throwaway database. Without `CASTTRACE_TEST_PG`, the database tests are skipped.

## Configuration

| Variable | Meaning |
|---|---|
| `DATABASE_URL` | `postgres://user:pass@host:5432/db?sslmode=verify-full&sslrootcert=/etc/ssl/rds/global-bundle.pem` (required) |
| `CASTTRACE_API_KEYS` | comma-separated keys that clients may use. List two while you rotate a key. |
| `CASTTRACE_ALLOW_ANONYMOUS` | `true` serves without keys, and only when no keys are set. Without either setting the server refuses to start. |
| `CASTTRACE_CORS_ORIGINS` | browser origins allowed to call the API, e.g. `https://casttrace.io` (`*` = any). Leave it unset when nothing calls the API from a browser. |
| `CASTTRACE_MIGRATE` | `false` = don't migrate at startup. Required when the server uses the read-only database user, as in AWS below. |
| `PORT` | default `8080` |

## Hosting it on AWS

The plan:

```
            internet (HTTPS)
                  │
   ECS Express Mode service ── Application Load Balancer (HTTPS, AWS-provided URL)
     └ Fargate task(s): casttrace serve          (read-only DB user, key from Secrets Manager)
                  │
   RDS PostgreSQL (casttrace)  ◄── casttrace ingest from your Mac (owner DB user)
```

Why these pieces:

- **ECS Express Mode** runs the container. AWS App Runner, the usual simple choice, stopped taking new customers on 30 April 2026, and Express Mode is the replacement AWS points to. One command creates the Fargate service, a load balancer with HTTPS and a `https://<name>.ecs.<region>.on.aws` URL, autoscaling, and security groups.
- **RDS PostgreSQL** holds the data.
- **Secrets Manager** holds the database URL and API keys, so they never sit in files or in the image.
- **ECR** stores the image.

Do the setup with an admin AWS profile. Your default profile is the `casttrace-mac` user, which has only the S3 permissions it needs, and that should stay true. If you don't have an admin profile yet, create an IAM user with `AdministratorAccess` (or use IAM Identity Center) and run `aws configure --profile admin`.

Use the same region as your S3 bucket. On the Mac you need AWS CLI v2 (recent, so it knows the `express-gateway-service` commands), Docker Desktop, and `psql` (`brew install libpq`).

```bash
export AWS_PROFILE=admin            # admin, for setup only; ingest uses your default (casttrace-mac) profile
export REGION=us-east-1             # same region as casttrace.io-bucket
export ACCOUNT=$(aws sts get-caller-identity --query Account --output text)
```

### 1. Database

Generate three passwords and save them in your password manager. Starting a command with a space keeps it out of zsh history once `setopt HIST_IGNORE_SPACE` is on.

```bash
 export ADMIN_PW=$(openssl rand -base64 30 | tr -d '/+=') OWNER_PW=$(openssl rand -base64 30 | tr -d '/+=') READER_PW=$(openssl rand -base64 30 | tr -d '/+=')
```

Create a security group. It lets in your VPC (where the API runs) and your current home IP (for ingest):

```bash
VPC=$(aws ec2 describe-vpcs --region $REGION --filters Name=is-default,Values=true --query 'Vpcs[0].VpcId' --output text)
CIDR=$(aws ec2 describe-vpcs --region $REGION --vpc-ids $VPC --query 'Vpcs[0].CidrBlock' --output text)
DB_SG=$(aws ec2 create-security-group --region $REGION --group-name casttrace-db --description "CastTrace Postgres" --vpc-id $VPC --query GroupId --output text)
aws ec2 authorize-security-group-ingress --region $REGION --group-id $DB_SG --protocol tcp --port 5432 --cidr $CIDR
aws ec2 authorize-security-group-ingress --region $REGION --group-id $DB_SG --protocol tcp --port 5432 --cidr $(curl -s https://checkip.amazonaws.com)/32
```

Create the database. It takes about 10 minutes.

```bash
aws rds create-db-instance --region $REGION \
  --db-instance-identifier casttrace-db --engine postgres \
  --db-instance-class db.t4g.micro --allocated-storage 20 --storage-type gp3 --storage-encrypted \
  --master-username casttrace_admin --master-user-password "$ADMIN_PW" --db-name casttrace \
  --vpc-security-group-ids $DB_SG --publicly-accessible \
  --backup-retention-period 7 --deletion-protection
aws rds wait db-instance-available --region $REGION --db-instance-identifier casttrace-db
DB_HOST=$(aws rds describe-db-instances --region $REGION --db-instance-identifier casttrace-db --query 'DBInstances[0].Endpoint.Address' --output text)
curl -so ~/rds-global-bundle.pem https://truststore.pki.rds.amazonaws.com/global/global-bundle.pem
```

"Publicly accessible" only means the database has an address outside the VPC. The security group still limits it to your VPC and your IP, and every connection uses verified TLS. If your home IP changes, add the new one with the second `authorize-security-group-ingress` command.

Create the two database users:

- `casttrace_owner` creates tables and loads data. Only ingest on your Mac uses it.
- `casttrace_reader` can only `SELECT`. This is the user the internet-facing server runs as.

```bash
PGPASSWORD=$ADMIN_PW psql "host=$DB_HOST dbname=casttrace user=casttrace_admin sslmode=verify-full sslrootcert=$HOME/rds-global-bundle.pem" <<SQL
CREATE ROLE casttrace_owner LOGIN PASSWORD '$OWNER_PW';
CREATE ROLE casttrace_reader LOGIN PASSWORD '$READER_PW';
GRANT CONNECT ON DATABASE casttrace TO casttrace_owner, casttrace_reader;
GRANT ALL ON SCHEMA public TO casttrace_owner;
GRANT USAGE ON SCHEMA public TO casttrace_reader;
SQL
PGPASSWORD=$OWNER_PW psql "host=$DB_HOST dbname=casttrace user=casttrace_owner sslmode=verify-full sslrootcert=$HOME/rds-global-bundle.pem" \
  -c "ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT SELECT ON TABLES TO casttrace_reader;"
```

### 2. Secrets

```bash
 export CASTTRACE_API_KEY=$(openssl rand -hex 32)     # the key your apps will send; save it too
 aws secretsmanager create-secret --region $REGION --name casttrace/api --secret-string \
  "{\"DATABASE_URL\":\"postgres://casttrace_reader:$READER_PW@$DB_HOST:5432/casttrace?sslmode=verify-full&sslrootcert=/etc/ssl/rds/global-bundle.pem\",\"CASTTRACE_API_KEYS\":\"$CASTTRACE_API_KEY\"}"
 aws secretsmanager create-secret --region $REGION --name casttrace/ingest --secret-string \
  "postgres://casttrace_owner:$OWNER_PW@$DB_HOST:5432/casttrace?sslmode=verify-full&sslrootcert=$HOME/rds-global-bundle.pem"
SECRET_ARN=$(aws secretsmanager describe-secret --region $REGION --secret-id casttrace/api --query ARN --output text)
INGEST_ARN=$(aws secretsmanager describe-secret --region $REGION --secret-id casttrace/ingest --query ARN --output text)
```

Let `casttrace-mac` read the ingest secret, and only that secret. That way the owner password never has to be stored on the Mac.

```bash
aws iam put-user-policy --user-name casttrace-mac --policy-name casttrace-ingest-secret --policy-document \
  "{\"Version\":\"2012-10-17\",\"Statement\":[{\"Effect\":\"Allow\",\"Action\":\"secretsmanager:GetSecretValue\",\"Resource\":\"$INGEST_ARN\"}]}"
```

### 3. Load the data

This creates the tables and uploads everything (about 100 MB the first time):

```bash
cd ~/Documents/Dev/CastTrace.io/CastTraceAPI
go mod tidy                                   # once
export DATABASE_URL=$(AWS_PROFILE=default aws secretsmanager get-secret-value --region $REGION --secret-id casttrace/ingest --query SecretString --output text)
go run ./cmd/casttrace ingest --data ../PodcastData
```

(`go build -o bin/casttrace ./cmd/casttrace` gives you a binary to reuse instead of `go run`.)

Without Go you can run ingest in Docker. Inside the image the certificate is at `/etc/ssl/rds/global-bundle.pem`, so point `sslrootcert` at that path:

```bash
docker build -t casttrace-api .
docker run --rm -v "$PWD/../PodcastData:/data:ro" -e DATABASE_URL="${DATABASE_URL/sslrootcert=*/sslrootcert=/etc/ssl/rds/global-bundle.pem}" \
  casttrace-api ingest --data /data
```

### 4. Roles for ECS (once per account)

```bash
aws iam create-role --role-name ecsTaskExecutionRole --assume-role-policy-document \
  '{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"ecs-tasks.amazonaws.com"},"Action":"sts:AssumeRole"}]}'
aws iam attach-role-policy --role-name ecsTaskExecutionRole --policy-arn arn:aws:iam::aws:policy/service-role/AmazonECSTaskExecutionRolePolicy
aws iam put-role-policy --role-name ecsTaskExecutionRole --policy-name casttrace-api-secret --policy-document \
  "{\"Version\":\"2012-10-17\",\"Statement\":[{\"Effect\":\"Allow\",\"Action\":\"secretsmanager:GetSecretValue\",\"Resource\":\"$SECRET_ARN\"}]}"

aws iam create-role --role-name ecsInfrastructureRoleForExpressServices --assume-role-policy-document \
  '{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"ecs.amazonaws.com"},"Action":"sts:AssumeRole"}]}'
aws iam attach-role-policy --role-name ecsInfrastructureRoleForExpressServices \
  --policy-arn arn:aws:iam::aws:policy/service-role/AmazonECSInfrastructureRoleforExpressGatewayServices
```

If either role already exists, skip its `create-role`. IAM changes take a minute to take effect, so if the next step says it can't assume a role, wait and run it again.

### 5. Image registry and first deploy

```bash
aws ecr create-repository --region $REGION --repository-name casttrace-api --image-scanning-configuration scanOnPush=true
cp deploy/aws.env.example deploy/aws.env      # then fill in REGION, ACCOUNT and SECRET_ARN (echo $SECRET_ARN)
deploy/release.sh
```

`release.sh` does the build, the push and the deploy:

1. It builds an ARM64 image. ARM Fargate is cheaper, and your Mac builds it natively.
2. It pushes the image to ECR with a timestamp tag.
3. The first time, it creates the Express Mode service:
   - 0.25 vCPU / 512 MB
   - 1–4 tasks, scaled on CPU
   - `/healthz` as the load balancer check
   - the read-only DB user, with `CASTTRACE_MIGRATE=false`

   After that, it rolls the new image out with no downtime.
4. It prints the service URL, shaped like `https://casttrace-api….ecs.<region>.on.aws`. Test it:

```bash
curl -H "Authorization: Bearer $CASTTRACE_API_KEY" https://<the printed URL>/v1/podcasts
```

### Day to day

- **After a show is processed and pulled**, refresh only that show:

  ```bash
  export DATABASE_URL=$(AWS_PROFILE=default aws secretsmanager get-secret-value --region $REGION --secret-id casttrace/ingest --query SecretString --output text)
  go run ./cmd/casttrace ingest --data ../PodcastData --show The_Tim_Dillon_Show
  ```

  Renames (`rename --show …`) are picked up the same way. Only changed transcripts are sent.
- **After code changes:** `deploy/release.sh`. Schema changes ship as new files in `internal/db/migrations/`. Run `ingest` or `migrate` with the owner URL before deploying. The server itself never changes the schema.
- **Rotating the API key:**
  1. Put `old,new` in the secret's `CASTTRACE_API_KEYS`, then run `release.sh` so tasks restart with the new secret.
  2. Move your clients to the new key.
  3. Remove the old key and run `release.sh` again.
- **Logs:** CloudWatch Logs (the service's log group), as one JSON line per request.

### Rough monthly cost (us-east-1, on-demand)

These are estimates, so check the AWS pricing calculator for your region.

| | |
|---|---|
| Fargate ARM, 1 × 0.25 vCPU / 0.5 GB | ~$7 |
| Application Load Balancer | ~$17 + traffic |
| RDS db.t4g.micro + 20 GB gp3 | ~$14 |
| Public IPv4 addresses (load balancer, task, database) | ~$15 |
| Secrets Manager (2 secrets), ECR, logs | ~$2 |
| **Total** | **≈ $55** |

### Later, when you need them

- **A custom domain** (`api.casttrace.io`): an ACM certificate plus a listener rule on the Express load balancer, and a DNS CNAME.
- **Rate limiting:** an AWS WAF rate-based rule on the load balancer.
- **Moving ingest into AWS:** a scheduled ECS task that runs `aws s3 sync` and then `casttrace ingest` beside the database.
- **High availability:** a Multi-AZ database, which doubles the RDS cost.

## Code layout

```
cmd/casttrace/          main: serve | ingest | migrate; driver_pgx.go (production), driver_pgtest.go (-tags pgtest)
internal/api/           HTTP handlers, auth, gzip, CORS, logging
internal/store/         every SQL query
internal/ingest/        PodcastData → database
internal/db/            connection + embedded migrations (migrations/*.sql, applied once, in order)
internal/pgtest/        a tiny test-only Postgres driver (lets the tests run without downloading pgx)
internal/testdb/        a fresh database per test
testdata/PodcastData/   small fixture shows used by the tests
deploy/                 release.sh + aws.env.example
```
# Castrace.io-web-backend
