// Package s3 implements storage.StoragePlugin against an S3-compatible
// object store. AWS S3, MinIO, Cloudflare R2, and Backblaze B2 all
// honour the same API surface; behavioural differences (path-style
// addressing, endpoint override, lack of Object Lock) are surfaced
// per-backend via Capabilities.
//
// URL format:
//
//	s3://<bucket>/<optional-prefix>?region=us-east-1&endpoint=https://...&path_style=true
//
// Query parameters:
//
//	region        explicit region; otherwise picked up from env/profile
//	endpoint      S3-compatible endpoint (MinIO, R2). Without this we
//	              talk to AWS S3.
//	path_style    "true" forces path-style addressing (bucket in path,
//	              not host); "false" forces virtual-hosted addressing
//	              (bucket in the hostname). Unset, a custom ?endpoint=
//	              defaults to path-style — right for MinIO/localstack
//	              with non-DNS bucket names, wrong for Alibaba Cloud
//	              OSS, which refuses path-style outright. Set it
//	              explicitly when the default does not suit the
//	              backend.
//	profile       AWS shared-config profile for this URL only
//	credentials_env  env-var prefix PFX holding PFX_ACCESS_KEY_ID,
//	              PFX_SECRET_ACCESS_KEY[, PFX_SESSION_TOKEN] for this
//	              URL only (see Authentication below)
//	storage_class default StorageClass for Put when none is set per-request.
//	conditional_put "native" vouches that a custom ?endpoint= enforces
//	              `If-None-Match: *` atomically (MinIO ≥ RELEASE.2024,
//	              Cloudflare R2). Without the vouch, custom endpoints
//	              report ConditionalPut=false so single-winner callers
//	              degrade loudly instead of trusting an unverified claim.
//	              An unvouched endpoint that REJECTS the header
//	              (NotImplemented; Alibaba Cloud OSS) is served with a
//	              read-before-write emulation instead.
//
// Authentication is delegated to the AWS SDK v2 default credential
// chain (env vars, IRSA, IAM role, profile, SSO). Inline credentials in
// the URL are not supported — operators set AWS_ACCESS_KEY_ID /
// AWS_SECRET_ACCESS_KEY in the agent's environment. When one command
// talks to two S3 endpoints that need different credentials (repo
// replicate), name them per URL:
//
//	profile=NAME          AWS shared-config profile for this URL
//	credentials_env=PFX   read PFX_ACCESS_KEY_ID, PFX_SECRET_ACCESS_KEY
//	                      (and optional PFX_SESSION_TOKEN) from the
//	                      environment; mutually exclusive with profile
package s3

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"github.com/cybertec-postgresql/pg_hardstorage/internal/airgap"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/plugin/storage"
)

// DefaultHTTPTimeout bounds an individual S3 request. The AWS SDK
// has built-in retry with exponential backoff for transient errors,
// but the per-attempt timeout is not set out of the box — without
// this, a stalled connection (TCP keepalive's hour-long default;
// half-open after a network partition; backend-side stuck-process)
// can hang well past any operator's RTO budget.
//
// 5 minutes is the upper bound for a single PUT of a large chunk
// (the SPEC tops chunk size at 256 KiB; in practice GET/PUT round-
// trips are sub-second). Operators wanting tighter timeouts pass a
// ctx with their own deadline; this is the floor below which we
// give up and let the SDK's retry layer take over.
const DefaultHTTPTimeout = 5 * time.Minute

func init() {
	storage.Register("s3", func() storage.StoragePlugin { return &Plugin{} })
}

// Plugin is the S3 StoragePlugin. Field set is locked at Open and
// not mutated thereafter, so concurrent Put/Get calls are safe.
type Plugin struct {
	storage.NopBarrier // an S3 PUT is server-side durable on 200-OK

	client       *s3.Client
	bucket       string
	prefix       string // includes a trailing "/" or is empty
	storageClass string
	region       string // resolved AWS region; reported via Region()

	// conditionalPut records whether this endpoint is trusted to
	// honour `If-None-Match: *` atomically. True for AWS proper;
	// false for ?endpoint= overrides unless the operator passes
	// ?conditional_put=native. See Capabilities.
	conditionalPut bool
	// vouched is true when the operator passed ?conditional_put=native.
	// Only used to word the error when the endpoint then proves it does
	// not implement the header.
	vouched bool

	// noCondPut and noCondCopy are set once the endpoint has answered a
	// conditional PutObject / CompleteMultipartUpload, respectively a
	// conditional CopyObject, with NotImplemented. Some S3-compatible
	// stores (Alibaba Cloud OSS, issue #98) refuse `If-None-Match: *`
	// outright instead of ignoring it. From then on IfNotExists is
	// emulated with HeadObject + unconditional write, the posture of
	// an sftp server without hardlink@openssh.com: ConditionalPut is
	// already reported false for such an endpoint, so the callers that
	// need a single winner are already on their read-back paths. A
	// vouched endpoint gets an error instead; see Put.
	noCondPut  atomic.Bool
	noCondCopy atomic.Bool
}

// Name implements storage.StoragePlugin.
func (p *Plugin) Name() string { return "s3" }

// Region implements storage.RegionAware. Returns the operator-set or
// SDK-resolved region. For S3-compat endpoints with no meaningful
// region the value is whatever the SDK defaulted to ("us-east-1");
// operators relying on residency gating should set the region
// explicitly via ?region=... in the URL.
func (p *Plugin) Region() string { return p.region }

// Open implements storage.StoragePlugin. Parses URL + query, builds
// an aws.Config via the default credential chain, and constructs an
// s3.Client. We do NOT verify bucket existence here — that's a
// HEAD-bucket round-trip every CLI invocation would pay for nothing.
// First failed Put / Get / List surfaces the error with the same
// fidelity.
func (p *Plugin) Open(ctx context.Context, cfg storage.StorageConfig) error {
	if cfg.URL == nil {
		return errors.New("s3: nil URL")
	}
	bucket, prefix, err := parseS3URL(cfg.URL)
	if err != nil {
		return err
	}

	q := cfg.URL.Query()
	region := q.Get("region")
	endpoint := q.Get("endpoint")
	// Addressing style: an EXPLICIT path_style wins; otherwise a custom
	// endpoint defaults to path-style.
	//
	// The default exists because MinIO/localstack are usually reached
	// with bucket names that are not DNS-valid, where virtual-hosted
	// addressing cannot work. But it used to be applied as
	// `pathStyle || endpoint != ""`, which made the parameter
	// one-way: with a custom endpoint set, path_style=false could not
	// turn it off, and there was no way to reach virtual-hosted style
	// at all. Alibaba Cloud OSS REQUIRES virtual-hosted addressing and
	// answers path-style with
	//
	//	403 SecondLevelDomainForbidden: Please use virtual hosted
	//	style to access.
	//
	// so every OSS repository failed at `repo init` with no way out
	// (issue #52).
	//
	// A non-boolean value is refused rather than silently read as
	// false — `path_style=1` quietly meaning "no" is how an operator
	// ends up debugging a 403 that their URL says should not happen.
	usePathStyle := endpoint != ""
	if raw := q.Get("path_style"); raw != "" {
		v, perr := strconv.ParseBool(raw)
		if perr != nil {
			return fmt.Errorf("s3: path_style=%q is not a boolean; want true or false "+
				"(true = bucket in the path, required by MinIO/localstack with non-DNS "+
				"bucket names; false = virtual-hosted, required by Alibaba Cloud OSS)", raw)
		}
		usePathStyle = v
	}
	storageClass := q.Get("storage_class")

	// Conditional-put honesty. AWS S3 enforces `If-None-Match: *`
	// natively and atomically. S3-COMPATIBLE endpoints are a mixed
	// bag — the contract harness has already caught MinIO silently
	// IGNORING the same directive on CopyObject (see
	// RenameIfNotExists below), and a backend that ignores it on
	// PutObject makes every single-winner assumption in the code
	// base silently false (shared-DEK mint, backup lease, audit
	// chain slots, repo-init HSREPO claim) — while the capability
	// claim simultaneously DISABLES the read-back/warning
	// mitigations built for honest-false backends. So: with an
	// ?endpoint= override the plugin reports ConditionalPut=false
	// unless the operator explicitly vouches for the endpoint with
	// ?conditional_put=native (MinIO ≥ RELEASE.2024-* and Cloudflare
	// R2 do enforce it).
	conditionalPut := endpoint == "" || q.Get("conditional_put") == "native"
	switch q.Get("conditional_put") {
	case "", "native":
	default:
		return fmt.Errorf("s3: unknown conditional_put=%q (want \"native\" or omit)", q.Get("conditional_put"))
	}

	// Per-request HTTP timeout. The SDK's default HTTPClient has
	// no overall timeout; combined with TCP keepalive's
	// hour-long default this can hang an agent indefinitely on
	// a stalled connection. Set DefaultHTTPTimeout as the upper
	// bound; operators wanting tighter limits pass a ctx with
	// a deadline.
	//
	// awshttp.NewBuildableClient (rather than a plain
	// *http.Client) is what lets the SDK extend the transport
	// with custom RootCAs from AWS_CA_BUNDLE / AWS_CA_BUNDLE_DATA.
	// A bare *http.Client doesn't satisfy the SDK's
	// WithTransportOptions interface, and config.LoadDefaultConfig
	// fails with "unable to add custom RootCAs HTTPClient" the
	// moment AWS_CA_BUNDLE is set in the environment — exactly
	// what self-signed-cert testing surfaced.
	httpClient := awshttp.NewBuildableClient().WithTimeout(DefaultHTTPTimeout)

	// Per-URL credentials (issue #76): the default chain is process-wide,
	// so two s3:// URLs in one command (repo replicate --from/--to) could
	// not authenticate differently. profile= selects a shared-config
	// profile; credentials_env=PREFIX reads PREFIX_ACCESS_KEY_ID,
	// PREFIX_SECRET_ACCESS_KEY and PREFIX_SESSION_TOKEN. Names only —
	// secrets never appear in the URL.
	profile := q.Get("profile")
	credsEnv := q.Get("credentials_env")
	if profile != "" && credsEnv != "" {
		return errors.New("s3: profile and credentials_env are mutually exclusive")
	}
	var envCreds aws.CredentialsProvider
	if credsEnv != "" {
		id, secret := os.Getenv(credsEnv+"_ACCESS_KEY_ID"), os.Getenv(credsEnv+"_SECRET_ACCESS_KEY")
		if id == "" || secret == "" {
			return fmt.Errorf("s3: credentials_env=%s: %s_ACCESS_KEY_ID and %s_SECRET_ACCESS_KEY must both be set",
				credsEnv, credsEnv, credsEnv)
		}
		envCreds = credentials.NewStaticCredentialsProvider(id, secret, os.Getenv(credsEnv+"_SESSION_TOKEN"))
	}

	awsCfg, err := awsconfig.LoadDefaultConfig(ctx,
		func(o *awsconfig.LoadOptions) error {
			if region != "" {
				o.Region = region
			}
			if profile != "" {
				o.SharedConfigProfile = profile
			}
			if envCreds != nil {
				o.Credentials = envCreds
			}
			o.HTTPClient = httpClient
			return nil
		},
	)
	if err != nil {
		return fmt.Errorf("s3: load aws config: %w", err)
	}
	awsCfg.Retryer = sdkRetryer(awsCfg.RetryMode, awsCfg.RetryMaxAttempts)
	if awsCfg.Region == "" {
		// AWS S3 needs a region; S3-compat endpoints often don't
		// care but we still need SOMETHING for the SDK's signer.
		// us-east-1 is the conventional default for legacy buckets.
		awsCfg.Region = "us-east-1"
	}

	// Checksum behaviour (issue #86).  aws-sdk-go-v2 v1.36+
	// defaults RequestChecksumCalculation to WhenSupported, which
	// adds an `x-amz-sdk-checksum-algorithm: CRC32` header and a
	// `x-amz-checksum-crc32: ...` body header to every PutObject.
	// Ceph-RGW-based S3-compatible services (Hetzner Object
	// Storage, some MinIO configurations, Backblaze B2 strict
	// mode) reject those headers with `400 InvalidRequest`,
	// which the reporter hit on the first chunk PUT.  Same story
	// for ResponseChecksumValidation: WhenSupported makes the
	// SDK log a noisy `WARN Response has no supported checksum`
	// per round-trip when the upstream omits the algorithm
	// header the SDK would validate against.
	//
	// We default both knobs to `WhenRequired` so the SDK only
	// adds / validates checksums when the operation explicitly
	// needs them (object-lock-protected uploads still get their
	// SHA-256 because RetainUntilDate uploads require it).  Note
	// that pg_hardstorage already content-addresses every chunk
	// by SHA-256 in the CAS layer — the SDK's CRC32 is a
	// duplicative defence layer that costs us compatibility with
	// half the S3-compat market for no real integrity gain.
	//
	// Operators who specifically want the v1.36+ default-on
	// behaviour (e.g. real AWS S3 with strict integrity checks)
	// can opt back in via `?checksum=when_supported` on the
	// repo URL.
	switch q.Get("checksum") {
	case "", "when_required", "required":
		awsCfg.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
		awsCfg.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
	case "when_supported", "supported":
		awsCfg.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenSupported
		awsCfg.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenSupported
	default:
		return fmt.Errorf("s3: unknown checksum=%q; want when_required (default) or when_supported",
			q.Get("checksum"))
	}

	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		if endpoint != "" {
			o.BaseEndpoint = aws.String(endpoint)
		}
		o.UsePathStyle = usePathStyle
	})

	// Air-gap gate. `airgapped: strict` promises every outbound path is
	// checked, and this plugin checked none: a custom ?endpoint= and the
	// public AWS endpoint alike were dialled unconditionally. Check what
	// the client will actually talk to — the resolved BaseEndpoint also
	// picks up AWS_ENDPOINT_URL(_S3) from the environment — and, with
	// none, the regional AWS host. That is the name an operator
	// allowlists (s3.<region>.amazonaws.com), including behind a VPC
	// gateway endpoint.
	effective := aws.ToString(client.Options().BaseEndpoint)
	if effective == "" {
		effective = "https://s3." + awsCfg.Region + ".amazonaws.com"
	}
	if err := airgap.Default().EndpointAllowed(effective); err != nil {
		return fmt.Errorf("s3: %w", err)
	}

	p.client = client
	p.bucket = bucket
	p.prefix = prefix
	p.storageClass = storageClass
	p.region = awsCfg.Region
	p.conditionalPut = conditionalPut
	p.vouched = q.Get("conditional_put") == "native"
	return nil
}

// parseS3URL pulls (bucket, prefix) from `s3://bucket/<prefix>`. The
// prefix is normalised to either empty or a string ending in `/`,
// so concatenation with a key always produces a valid object path.
func parseS3URL(u *url.URL) (bucket, prefix string, err error) {
	if u.Scheme != "s3" {
		return "", "", fmt.Errorf("s3: scheme %q (want s3)", u.Scheme)
	}
	bucket = u.Host
	if bucket == "" {
		return "", "", errors.New("s3: URL has no bucket (use s3://<bucket>/<prefix>)")
	}
	prefix = strings.TrimPrefix(u.Path, "/")
	if prefix != "" && !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	return bucket, prefix, nil
}

// Close implements storage.StoragePlugin. The S3 client has no
// long-lived resources to release, so this is a no-op.
func (p *Plugin) Close() error { return nil }

// fullKey prepends the configured prefix to key.
func (p *Plugin) fullKey(key string) string {
	return p.prefix + key
}

// Capabilities implements storage.StoragePlugin. WORM is reported as
// available because S3 supports Object Lock; Capabilities() doesn't
// know if a specific bucket has Object Lock enabled — that surfaces
// at SetRetention time as a 400 from the API.
func (p *Plugin) Capabilities() storage.Capabilities {
	return storage.Capabilities{
		WORM:                   true,
		ConditionalPut:         p.conditionalPut,
		Multipart:              true,
		ServerSideEncryption:   true,
		CrossRegionReplicate:   true,
		StorageClassSelectable: true,
		InlineDurable:          true, // a 200-OK PUT is durable
	}
}

// Put implements storage.StoragePlugin.
//
// Conditional writes use S3's `If-None-Match: *` header — atomic at
// the service level. Storage class falls back to the URL-level
// default when PutOptions.StorageClass is empty.
//
// Top-of-method ctx.Err() check matches the fs plugin's posture.
// The AWS SDK respects ctx through every call, so an in-flight
// request IS interruptible — but an already-cancelled ctx is
// cheaper to surface here than to reach the SDK's resolve-endpoint
// + sign-request + DNS work that happens before the HTTP call.
func (p *Plugin) Put(ctx context.Context, key string, r io.Reader, opts storage.PutOptions) (storage.PutResult, error) {
	if err := ctx.Err(); err != nil {
		return storage.PutResult{}, err
	}
	in := &s3.PutObjectInput{
		Bucket: aws.String(p.bucket),
		Key:    aws.String(p.fullKey(key)),
		Body:   r,
	}
	if opts.IfNotExists {
		in.IfNoneMatch = aws.String("*")
	}
	if opts.ContentLength > 0 {
		in.ContentLength = aws.Int64(opts.ContentLength)
	}
	storageClass := opts.StorageClass
	if storageClass == "" {
		storageClass = p.storageClass
	}
	if storageClass != "" {
		in.StorageClass = s3types.StorageClass(storageClass)
	}
	if len(opts.Metadata) > 0 {
		in.Metadata = opts.Metadata
	}
	if !opts.RetainUntil.IsZero() {
		in.ObjectLockRetainUntilDate = aws.Time(opts.RetainUntil)
		// PutOptions.RetentionMode selects compliance vs governance.
		// Empty defaults to compliance — the regulatory-grade
		// posture (even root credentials cannot delete before the
		// deadline). Operators wanting the more permissive
		// governance mode (BypassGovernance permission can delete)
		// set it explicitly.
		switch opts.RetentionMode {
		case storage.WORMGovernance:
			in.ObjectLockMode = s3types.ObjectLockModeGovernance
		default:
			in.ObjectLockMode = s3types.ObjectLockModeCompliance
		}
	}

	// Capture body size BEFORE the Put — the AWS SDK needs
	// the underlying reader to remain a Seeker (for SigV4
	// payload checksum without TLS), so we can't wrap.
	// Three sources of truth, in priority:
	//   1. opts.ContentLength when the caller knows
	//   2. r.Size() when r is bytes.Reader / strings.Reader
	//      / similar (the contract harness uses these)
	//   3. r.Stat().Size() when r is *os.File
	// Anything else stays 0 — a pure streaming source
	// without metadata can't be measured pre-flight, and
	// faking it would be worse than honest zero.
	bodySize := opts.ContentLength
	if bodySize == 0 {
		if sized, ok := r.(interface{ Size() int64 }); ok {
			bodySize = sized.Size()
		} else if statf, ok := r.(interface{ Stat() (os.FileInfo, error) }); ok {
			if fi, err := statf.Stat(); err == nil {
				bodySize = fi.Size()
			}
		}
	}

	// Large bodies go up in parts: a single PutObject is capped at 5 GiB
	// and needs a seekable body (see multipart.go).
	if bodySize > multipartThreshold {
		return p.putMultipart(ctx, key, r, bodySize, opts, in)
	}
	// A small body that cannot seek (a stream) is buffered: the SDK needs
	// to rewind it to sign the payload.
	if _, seekable := r.(io.Seeker); !seekable {
		buf, rerr := io.ReadAll(io.LimitReader(r, multipartThreshold+1))
		if rerr != nil {
			return storage.PutResult{}, fmt.Errorf("s3: put %q: read body: %w", key, rerr)
		}
		if int64(len(buf)) > multipartThreshold {
			return storage.PutResult{}, fmt.Errorf("s3: put %q: unseekable body over %d bytes needs PutOptions.ContentLength (multipart upload must know the size)", key, multipartThreshold)
		}
		in.Body = bytes.NewReader(buf)
		if bodySize == 0 {
			bodySize = int64(len(buf))
		}
	}
	if opts.IfNotExists && p.noCondPut.Load() {
		return p.putEmulated(ctx, key, in, bodySize)
	}
	// Where the body starts, so the emulated retry below can rewind
	// to the same place the SDK did. in.Body is seekable on this path:
	// either the caller's reader was, or it was buffered above.
	var bodyStart int64
	if sk, ok := in.Body.(io.Seeker); ok {
		bodyStart, _ = sk.Seek(0, io.SeekCurrent)
	}
	var callOpts []func(*s3.Options)
	if opts.IfNotExists {
		callOpts = append(callOpts, retryConditionalConflict)
	}
	out, err := p.client.PutObject(ctx, in, callOpts...)
	if err != nil {
		if isPreconditionFailed(err) {
			return storage.PutResult{}, fmt.Errorf("%w: %s", storage.ErrAlreadyExists, key)
		}
		if opts.IfNotExists && isNotImplemented(err) {
			if cerr := p.conditionalPutRefused(key, err); cerr != nil {
				return storage.PutResult{}, cerr
			}
			if sk, ok := in.Body.(io.Seeker); ok {
				if _, serr := sk.Seek(bodyStart, io.SeekStart); serr != nil {
					return storage.PutResult{}, fmt.Errorf("s3: put %q: rewind body for unconditional write: %w", key, serr)
				}
			}
			return p.putEmulated(ctx, key, in, bodySize)
		}
		return storage.PutResult{}, fmt.Errorf("s3: put %q: %w", key, err)
	}
	return putResult(key, bodySize, out.ETag, out.VersionId), nil
}

// conditionalPutRefused decides what a NotImplemented answer to a
// conditional write means for this endpoint. On an unvouched custom
// endpoint it switches the plugin to the emulated path and returns
// nil; ConditionalPut was already reported false, so no caller loses
// a guarantee it was promised. On AWS proper, or when the operator
// vouched with ?conditional_put=native, it returns an error: a silent
// downgrade there would make the capability claim a lie.
func (p *Plugin) conditionalPutRefused(key string, err error) error {
	if !p.conditionalPut {
		p.noCondPut.Store(true)
		return nil
	}
	if p.vouched {
		return fmt.Errorf("s3: put %q: the endpoint does not implement conditional writes (If-None-Match: *) "+
			"although ?conditional_put=native vouches that it does; drop the parameter so IfNotExists is "+
			"emulated with a read before each write: %w", key, err)
	}
	return fmt.Errorf("s3: put %q: %w", key, err)
}

// putEmulated is Put for an endpoint that rejects `If-None-Match: *`:
// HeadObject, then an unconditional PutObject. Not atomic; two writers
// in the window both succeed and the later one wins, which is why the
// plugin reports ConditionalPut=false for the endpoint and never takes
// this path on a vouched one.
func (p *Plugin) putEmulated(ctx context.Context, key string, in *s3.PutObjectInput, bodySize int64) (storage.PutResult, error) {
	if err := p.refuseIfPresent(ctx, key); err != nil {
		return storage.PutResult{}, err
	}
	in.IfNoneMatch = nil
	out, err := p.client.PutObject(ctx, in)
	if err != nil {
		return storage.PutResult{}, fmt.Errorf("s3: put %q: %w", key, err)
	}
	return putResult(key, bodySize, out.ETag, out.VersionId), nil
}

// refuseIfPresent is the read half of the emulated IfNotExists:
// ErrAlreadyExists when key is present, nil when it is absent.
func (p *Plugin) refuseIfPresent(ctx context.Context, key string) error {
	_, err := p.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(p.bucket),
		Key:    aws.String(p.fullKey(key)),
	})
	switch {
	case err == nil:
		return fmt.Errorf("%w: %s", storage.ErrAlreadyExists, key)
	case isNotFound(err):
		return nil
	default:
		return fmt.Errorf("s3: put %q: precheck head: %w", key, err)
	}
}

func putResult(key string, size int64, etag, versionID *string) storage.PutResult {
	res := storage.PutResult{Key: key, Size: size}
	if etag != nil {
		res.ETag = *etag
	}
	if versionID != nil {
		res.VersionID = *versionID
	}
	return res
}

// Get implements storage.StoragePlugin.
func (p *Plugin) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out, err := p.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(p.bucket),
		Key:    aws.String(p.fullKey(key)),
	})
	if err != nil {
		if isNotFound(err) {
			return nil, fmt.Errorf("%w: %s", storage.ErrNotFound, key)
		}
		return nil, fmt.Errorf("s3: get %q: %w", key, err)
	}
	return out.Body, nil
}

// GetFrom implements storage.OffsetReadAware with a Range request.
func (p *Plugin) GetFrom(ctx context.Context, key string, offset int64) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out, err := p.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(p.bucket),
		Key:    aws.String(p.fullKey(key)),
		Range:  aws.String(fmt.Sprintf("bytes=%d-", offset)),
	})
	if err != nil {
		if isNotFound(err) {
			return nil, fmt.Errorf("%w: %s", storage.ErrNotFound, key)
		}
		return nil, fmt.Errorf("s3: get %q from byte %d: %w", key, offset, err)
	}
	return out.Body, nil
}

// Stat implements storage.StoragePlugin.
func (p *Plugin) Stat(ctx context.Context, key string) (storage.ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return storage.ObjectInfo{}, err
	}
	out, err := p.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(p.bucket),
		Key:    aws.String(p.fullKey(key)),
	})
	if err != nil {
		if isNotFound(err) {
			return storage.ObjectInfo{}, fmt.Errorf("%w: %s", storage.ErrNotFound, key)
		}
		return storage.ObjectInfo{}, fmt.Errorf("s3: head %q: %w", key, err)
	}
	return objectInfoFrom(key, out), nil
}

// Delete implements storage.StoragePlugin. Idempotent.
func (p *Plugin) Delete(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := p.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(p.bucket),
		Key:    aws.String(p.fullKey(key)),
	})
	if err != nil && !isNotFound(err) {
		return fmt.Errorf("s3: delete %q: %w", key, err)
	}
	return nil
}

// List implements storage.StoragePlugin. Paginates ListObjectsV2
// transparently.
func (p *Plugin) List(ctx context.Context, prefix string) iter.Seq2[storage.ObjectInfo, error] {
	full := p.fullKey(prefix)
	return func(yield func(storage.ObjectInfo, error) bool) {
		// Pre-walk ctx check; per-entry checks inside the loop
		// cooperate with the paginator's own ctx-aware NextPage.
		if err := ctx.Err(); err != nil {
			yield(storage.ObjectInfo{}, err)
			return
		}
		paginator := s3.NewListObjectsV2Paginator(p.client, &s3.ListObjectsV2Input{
			Bucket: aws.String(p.bucket),
			Prefix: aws.String(full),
		})
		for paginator.HasMorePages() {
			page, err := paginator.NextPage(ctx)
			if err != nil {
				yield(storage.ObjectInfo{}, fmt.Errorf("s3: list %q: %w", prefix, err))
				return
			}
			for _, obj := range page.Contents {
				if obj.Key == nil {
					continue
				}
				// Strip the configured prefix from the returned key
				// so downstream code sees the same shape it would
				// see from a file:// repo.
				rel := strings.TrimPrefix(*obj.Key, p.prefix)
				info := storage.ObjectInfo{
					Key: rel,
				}
				if obj.Size != nil {
					info.Size = *obj.Size
				}
				if obj.LastModified != nil {
					info.ModTime = *obj.LastModified
				}
				if obj.ETag != nil {
					info.ETag = *obj.ETag
				}
				if obj.StorageClass != "" {
					info.StorageClass = string(obj.StorageClass)
				}
				if !yield(info, nil) {
					return
				}
			}
		}
	}
}

// RenameIfNotExists implements storage.StoragePlugin via copy +
// delete. Atomicity is enforced on the destination side via
// `If-None-Match: *` on the CopyObject. The source is then deleted;
// a crash between copy and delete leaves a stale src object that
// the next backup-orchestrator commit's tmp-cleanup logic reaps,
// or that GC sweeps.
//
// Race window: If two concurrent renames target the same dst, the
// second's CopyObject fails with PreconditionFailed and the caller
// gets ErrAlreadyExists — the same semantic the fs plugin has via
// link(2). Net effect: same correctness, slightly larger window
// (3 round-trips instead of 1 syscall).
//
// Source-delete error handling: a Delete failure after a successful
// Copy is REPORTED to the caller (wrapped, with the dst already
// committed to the new key). The orphaned src object will be reaped
// by the next tmp-cleanup or GC pass, but the operator needs the
// signal — silently swallowing the error means costs accumulate
// invisibly until someone notices the bucket grew. NotFound on the
// delete is tolerated (idempotent re-rename, or a concurrent sweep).
func (p *Plugin) RenameIfNotExists(ctx context.Context, src, dst string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Defence in depth: HEAD dst FIRST and refuse if it
	// exists.  Without this we relied on
	// `IfNoneMatch: "*"` on CopyObject; AWS S3 honours that
	// directive but several S3-compat backends — including
	// MinIO as of RELEASE.2025-01-20T14-49-07Z — silently
	// IGNORE it on CopyObject and proceed with the
	// overwrite.  The contract harness caught this:
	// dst-present + RenameIfNotExists succeeded and
	// clobbered the existing object.  For
	// manifest-commit semantics that's a data-loss class
	// bug — two backups racing the same backup ID would
	// silently overwrite each other.
	//
	// The HEAD-then-CopyObject pattern has an unavoidable
	// race window between the HEAD and the COPY (a
	// concurrent writer can land in between), but the
	// agent serialises commits per backup ID via the audit
	// chain anyway, so the race window doesn't matter in
	// practice.  The IfNoneMatch directive remains as a
	// SECOND line of defence on backends that honour it.
	if _, err := p.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(p.bucket),
		Key:    aws.String(p.fullKey(dst)),
	}); err == nil {
		return fmt.Errorf("%w: %s", storage.ErrAlreadyExists, dst)
	} else if !isNotFound(err) {
		return fmt.Errorf("s3: rename precheck head %q: %w", dst, err)
	}

	copyIn := &s3.CopyObjectInput{
		Bucket:     aws.String(p.bucket),
		Key:        aws.String(p.fullKey(dst)),
		CopySource: aws.String(url.PathEscape(p.bucket + "/" + p.fullKey(src))),
	}
	var err error
	if p.noCondCopy.Load() {
		_, err = p.client.CopyObject(ctx, copyIn)
	} else {
		copyIn.IfNoneMatch = aws.String("*")
		_, err = p.client.CopyObject(ctx, copyIn, retryConditionalConflict)
		if err != nil && isNotImplemented(err) {
			// The store refuses the directive rather than ignoring it
			// (OSS, #98). Either way the HEAD above is the guard that
			// holds on every store; the copy itself carries no
			// exclusion from here on, exactly as on MinIO.
			p.noCondCopy.Store(true)
			copyIn.IfNoneMatch = nil
			_, err = p.client.CopyObject(ctx, copyIn)
		}
	}
	if err != nil {
		if isPreconditionFailed(err) {
			return fmt.Errorf("%w: %s", storage.ErrAlreadyExists, dst)
		}
		if isNotFound(err) {
			return fmt.Errorf("%w: src %s", storage.ErrNotFound, src)
		}
		return fmt.Errorf("s3: copy %q -> %q: %w", src, dst, err)
	}
	// Delete src. Tolerate NotFound (idempotency); surface anything
	// else — the dst commit already succeeded, but the operator still
	// needs to know an orphan was left behind.
	if _, err := p.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(p.bucket),
		Key:    aws.String(p.fullKey(src)),
	}); err != nil && !isNotFound(err) {
		return fmt.Errorf("s3: rename %q -> %q: copy succeeded but unlink src failed: %w",
			src, dst, err)
	}
	return nil
}

// SetRetention implements storage.StoragePlugin. Maps the WORMMode
// to S3 Object Lock's GOVERNANCE / COMPLIANCE.
func (p *Plugin) SetRetention(ctx context.Context, key string, until time.Time, mode storage.WORMMode) error {
	var lockMode s3types.ObjectLockRetentionMode
	switch mode {
	case storage.WORMNone:
		return nil
	case storage.WORMGovernance:
		lockMode = s3types.ObjectLockRetentionModeGovernance
	case storage.WORMCompliance:
		lockMode = s3types.ObjectLockRetentionModeCompliance
	default:
		return fmt.Errorf("s3: unknown WORM mode %q", mode)
	}
	_, err := p.client.PutObjectRetention(ctx, &s3.PutObjectRetentionInput{
		Bucket: aws.String(p.bucket),
		Key:    aws.String(p.fullKey(key)),
		Retention: &s3types.ObjectLockRetention{
			Mode:            lockMode,
			RetainUntilDate: aws.Time(until),
		},
	})
	if err != nil {
		return fmt.Errorf("s3: set retention %q: %w", key, err)
	}
	return nil
}

// Retention implements storage.RetentionAware via GetObjectRetention.
func (p *Plugin) Retention(ctx context.Context, key string) (time.Time, storage.WORMMode, error) {
	out, err := p.client.GetObjectRetention(ctx, &s3.GetObjectRetentionInput{
		Bucket: aws.String(p.bucket),
		Key:    aws.String(p.fullKey(key)),
	})
	if err != nil {
		return time.Time{}, storage.WORMNone, fmt.Errorf("s3: get retention %q: %w", key, err)
	}
	if out.Retention == nil || out.Retention.RetainUntilDate == nil {
		return time.Time{}, storage.WORMNone, nil
	}
	var mode storage.WORMMode
	switch out.Retention.Mode {
	case s3types.ObjectLockRetentionModeGovernance:
		mode = storage.WORMGovernance
	case s3types.ObjectLockRetentionModeCompliance:
		mode = storage.WORMCompliance
	default:
		return time.Time{}, storage.WORMNone, fmt.Errorf("s3: get retention %q: unknown lock mode %q", key, out.Retention.Mode)
	}
	return out.Retention.RetainUntilDate.UTC(), mode, nil
}

// objectInfoFrom builds a storage.ObjectInfo from a HeadObject result.
func objectInfoFrom(key string, out *s3.HeadObjectOutput) storage.ObjectInfo {
	info := storage.ObjectInfo{Key: key}
	if out.ContentLength != nil {
		info.Size = *out.ContentLength
	}
	if out.LastModified != nil {
		info.ModTime = *out.LastModified
	}
	if out.ETag != nil {
		info.ETag = *out.ETag
	}
	if out.StorageClass != "" {
		info.StorageClass = string(out.StorageClass)
	}
	if out.Metadata != nil {
		info.Metadata = out.Metadata
	}
	return info
}

// isNotFound reports whether err is an S3 NoSuchKey / NotFound /
// 404. The SDK exposes typed errors but the structured-error API
// varies per operation; the smithy.APIError code is the most
// portable path.
func isNotFound(err error) bool {
	var ae smithy.APIError
	if errors.As(err, &ae) {
		switch ae.ErrorCode() {
		case "NoSuchKey", "NotFound", "404":
			return true
		}
	}
	var nsk *s3types.NoSuchKey
	return errors.As(err, &nsk)
}

// isPreconditionFailed reports whether err corresponds to a
// PreconditionFailed (412) — what S3 returns when If-None-Match
// rejects an overwrite. The HTTP status is checked as well as the
// code: some S3-compatible stores answer 412 with an empty or
// non-standard error body.
func isPreconditionFailed(err error) bool {
	var ae smithy.APIError
	if errors.As(err, &ae) {
		switch ae.ErrorCode() {
		case "PreconditionFailed", "412":
			return true
		}
	}
	var re *awshttp.ResponseError
	return errors.As(err, &re) && re.HTTPStatusCode() == http.StatusPreconditionFailed
}

// isNotImplemented reports whether err is the store saying it does
// not implement something the request asked for: S3 code
// NotImplemented (OSS sends it with HTTP 400) or HTTP 501.
func isNotImplemented(err error) bool {
	var ae smithy.APIError
	if errors.As(err, &ae) && ae.ErrorCode() == "NotImplemented" {
		return true
	}
	var re *awshttp.ResponseError
	return errors.As(err, &re) && re.HTTPStatusCode() == http.StatusNotImplemented
}

// conditionalConflictAttempts bounds the retries of a conditional
// write that S3 rejected with 409 ConditionalRequestConflict.
const conditionalConflictAttempts = 5

// retryConditionalConflict makes the SDK retry, with its usual
// backoff, a conditional write answered with 409
// ConditionalRequestConflict.
//
// S3 returns that when another conditional write to the same key is
// in flight, and documents it as retryable: the retry either succeeds
// or meets the racer's committed object as 412, which Put maps to
// ErrAlreadyExists. The SDK's default retryer does not know the code,
// so a benign race used to surface as a hard failure of a chunk or
// manifest write. The SDK rewinds a seekable body itself; a
// non-seekable one fails as it did before.
func retryConditionalConflict(o *s3.Options) {
	o.Retryer = retry.AddWithMaxAttempts(
		retry.AddWithErrorCodes(o.Retryer, "ConditionalRequestConflict"),
		conditionalConflictAttempts)
}
