package s3gw

import (
	"time"

	"github.com/lu2000luk/kild/core/config"
)

// Settings. listen and host are read by whoever starts the listener (and by
// the main listener for host-routed requests); the rest are read per request.
var (
	SetListen = config.NewString("s3.gateway.listen", ":7690", config.NeedsRestart(),
		config.Desc("S3 gateway listen address", "Address the S3 gateway's own listener binds (host:port). Empty: no own listener; the gateway is then only reachable on the main listener through s3.gateway.host."))
	SetHost = config.NewString("s3.gateway.host", "",
		config.Desc("S3 gateway host name", "Host name clients use for the S3 endpoint, e.g. s3.example.com. When set, requests to this host on the main listener go to the gateway, and <bucket>.<host> selects a bucket (virtual-host style; needs a wildcard DNS record and certificate). Empty: path-style only, on the gateway's own listener."))
	SetRegion = config.NewString("s3.gateway.region", "kild",
		config.Desc("S3 region name", "Region the gateway reports (GetBucketLocation, presigned URLs, the REGION variable of buckets). Clients sign requests for it."))
	SetAcceptAnyRegion = config.NewBool("s3.gateway.accept_any_region", true,
		config.Desc("Accept any signed region", "Accept requests signed for any region. Off: only s3.gateway.region and us-east-1 (the SDK default) are accepted."), config.IsAdvanced())
	SetMaxSkew = config.NewDuration("s3.gateway.max_skew", 15*time.Minute, config.UnitOf("ms"), config.Range(1000, 24*3600*1000),
		config.Desc("Max clock skew", "How far a signed request's time (x-amz-date) may be from the server's clock. AWS uses 15 minutes."), config.IsAdvanced())
	SetPresignMaxExpiry = config.NewDuration("s3.gateway.presign.max_expiry", 7*24*time.Hour, config.UnitOf("ms"), config.Range(1000, 7*24*3600*1000),
		config.Desc("Presigned URL max lifetime", "Longest X-Amz-Expires a presigned URL may carry. AWS's limit, and the maximum, is 7 days."))
	SetPresignDefaultExpiry = config.NewDuration("s3.gateway.presign.default_expiry", time.Hour, config.UnitOf("ms"), config.Range(1000, 7*24*3600*1000),
		config.Desc("Presigned URL default lifetime", "Lifetime of presigned URLs made by the API and the UI when the caller does not choose one."))
	SetCORSOrigins = config.NewString("s3.gateway.cors.origins", "*",
		config.Desc("CORS allowed origins", "Comma-separated origins browsers may call the S3 gateway from (e.g. https://app.example.com,https://admin.example.com). *: any origin. Empty: no CORS headers, browsers are refused."))
	SetCORSMaxAge = config.NewDuration("s3.gateway.cors.max_age", time.Hour, config.UnitOf("ms"), config.Range(0, 24*3600*1000),
		config.Desc("CORS preflight cache", "How long browsers may cache a preflight answer (Access-Control-Max-Age): for buckets without CORS rules, and for rules without a max age of their own."), config.IsAdvanced())
	SetCORSMaxRules = config.NewInt("s3.gateway.cors.max_rules", 100, config.Range(1, 1000),
		config.Desc("Max CORS rules per bucket", "Most CORS rules one bucket may have. S3 and R2 allow 100."), config.IsAdvanced())
	SetPublicAllowed = config.NewBool("s3.gateway.public.allowed", true,
		config.Desc("Allow public buckets", "Whether buckets may be made public (anonymous reads). Off: anonymous requests are refused on every bucket at once, and making a bucket public is refused when staged."))
	SetPublicMaxPrefixes = config.NewInt("s3.gateway.public.max_prefixes", 50, config.Range(1, 1000),
		config.Desc("Max public prefixes per bucket", "Most folders (key prefixes) one bucket may make public on their own."), config.IsAdvanced())
	SetMaxObjectBytes = config.NewInt("s3.gateway.max_object_bytes", 5<<40, config.UnitOf("bytes"), config.Range(1, 1<<50),
		config.Desc("Max object size", "Largest single PutObject or UploadPart body, and the largest copy. AWS allows 5 GiB per PUT and 5 TiB per object."))
	SetMaxMetadataBytes = config.NewInt("s3.gateway.max_metadata_bytes", 2048, config.UnitOf("bytes"), config.Range(0, 1<<20),
		config.Desc("Max user metadata", "Largest total size of x-amz-meta-* names and values on one object. AWS allows 2 KiB."), config.IsAdvanced())
	SetMaxXMLBytes = config.NewInt("s3.gateway.max_xml_bytes", 4<<20, config.UnitOf("bytes"), config.Range(1024, 1<<30),
		config.Desc("Max XML request body", "Largest XML body the gateway parses (DeleteObjects, CompleteMultipartUpload)."), config.IsAdvanced())
	SetMaxChunkBytes = config.NewInt("s3.gateway.max_aws_chunk_bytes", 16<<20, config.UnitOf("bytes"), config.Range(8192, 1<<30),
		config.Desc("Max aws-chunked chunk", "Largest single chunk in an aws-chunked (streaming) upload body. SDKs send 64 KiB to 1 MiB chunks."), config.IsAdvanced())
	SetMaxHeaderBytes = config.NewInt("s3.gateway.max_header_bytes", 1<<20, config.UnitOf("bytes"), config.Range(4096, 64<<20), config.NeedsRestart(),
		config.Desc("Max request header size", "Largest request line plus headers the gateway's listener reads."), config.IsAdvanced())
	SetReadHeaderTimeout = config.NewDuration("s3.gateway.read_header_timeout", 30*time.Second, config.UnitOf("ms"), config.Range(0, 3600*1000), config.NeedsRestart(),
		config.Desc("Header read timeout", "How long a client may take to send request headers. 0: no limit."), config.IsAdvanced())
	SetReadTimeout = config.NewDuration("s3.gateway.read_timeout", 0, config.UnitOf("ms"), config.Range(0, 7*24*3600*1000), config.NeedsRestart(),
		config.Desc("Request read timeout", "How long reading a whole request, body included, may take. 0: no limit (large uploads take long)."), config.IsAdvanced())
	SetWriteTimeout = config.NewDuration("s3.gateway.write_timeout", 0, config.UnitOf("ms"), config.Range(0, 7*24*3600*1000), config.NeedsRestart(),
		config.Desc("Response write timeout", "How long writing a whole response may take. 0: no limit (large downloads take long)."), config.IsAdvanced())
	SetIdleTimeout = config.NewDuration("s3.gateway.idle_timeout", 2*time.Minute, config.UnitOf("ms"), config.Range(0, 3600*1000), config.NeedsRestart(),
		config.Desc("Keep-alive idle timeout", "How long an idle keep-alive connection stays open. 0: the read timeout."), config.IsAdvanced())
	SetShutdownGrace = config.NewDuration("s3.gateway.shutdown_grace", 10*time.Second, config.UnitOf("ms"), config.Range(0, 3600*1000),
		config.Desc("Shutdown grace", "How long the gateway waits for in-flight requests when the server stops."), config.IsAdvanced())
	SetStreamChunkBytes = config.NewInt("storage.stream.chunk_bytes", 1<<20, config.UnitOf("bytes"), config.Range(4096, 64<<20),
		config.Desc("Storage stream chunk", "Size of the data messages the core sends to and receives from storage components when streaming objects."), config.IsAdvanced())
)
