// Ready-made connection snippets for a bucket: environment variables and the
// usual clients (AWS SDK for JavaScript v3, boto3, MinIO Go, rclone, mc,
// curl). Two flavours: literal values (a new key's secret, shown once) and
// references a Kild service writes in its variables (`${{ Media.ACCESS_KEY_ID }}`).
import { slugLabel } from "@/lib/dns";

export interface Creds {
  endpoint: string;
  region: string;
  bucket: string;
  accessKeyId: string;
  /** Absent: a placeholder is written (secrets are shown once, never stored by the UI). */
  secretAccessKey?: string;
}

/** The variables every bucket resource exports (docs/24-p2-storage.md "Kild buckets"). */
export const bucketVariables = [
  { key: "BUCKET", description: "The S3 bucket name clients use" },
  { key: "ENDPOINT", description: "The S3 endpoint URL" },
  { key: "REGION", description: "The region to sign requests for" },
  { key: "ACCESS_KEY_ID", description: "The current key's access key id" },
  { key: "SECRET_ACCESS_KEY", description: "The current key's secret (sealed)" },
  { key: "AWS_ENDPOINT_URL_S3", description: "Read by AWS SDKs and the AWS CLI automatically" },
  { key: "AWS_REGION", description: "Read by AWS SDKs automatically" },
  { key: "AWS_ACCESS_KEY_ID", description: "Read by AWS SDKs automatically" },
  { key: "AWS_SECRET_ACCESS_KEY", description: "Read by AWS SDKs automatically (sealed)" },
  { key: "S3_BUCKET", description: "The bucket name, under a common alias" },
] as const;

/** What to write before the dot in `${{ ref.KEY }}`: the name when it is a plain token, else its DNS label. */
export const refName = (name: string) => (/^[A-Za-z_][A-Za-z0-9_-]*$/.test(name) ? name : slugLabel(name));

export const reference = (name: string, key: string) => `\${{ ${refName(name)}.${key} }}`;

/** Creds whose values are references to the bucket's variables, for a service's Variables tab. */
export const referenced = (name: string): Creds => ({
  endpoint: reference(name, "ENDPOINT"),
  region: reference(name, "REGION"),
  bucket: reference(name, "BUCKET"),
  accessKeyId: reference(name, "ACCESS_KEY_ID"),
  secretAccessKey: reference(name, "SECRET_ACCESS_KEY"),
});

const SECRET = "<secret shown once when the key was made>";
const secret = (c: Creds) => c.secretAccessKey || SECRET;

export type SnippetId = "env" | "aws-js" | "boto3" | "go" | "rclone" | "mc" | "curl";

export const snippetTabs: { id: SnippetId; label: string; lang: string }[] = [
  { id: "env", label: ".env", lang: "dotenv" },
  { id: "aws-js", label: "AWS SDK (JS v3)", lang: "ts" },
  { id: "boto3", label: "boto3", lang: "python" },
  { id: "go", label: "Go (minio)", lang: "go" },
  { id: "rclone", label: "rclone", lang: "ini" },
  { id: "mc", label: "mc", lang: "sh" },
  { id: "curl", label: "curl", lang: "sh" },
];

/** host[:port] of an endpoint URL, for clients that want it without the scheme. */
export function hostOf(endpoint: string): { host: string; secure: boolean } {
  const m = /^(https?):\/\/([^/]+)/i.exec(endpoint.trim());
  return m ? { host: m[2]!, secure: m[1]!.toLowerCase() === "https" } : { host: endpoint.trim(), secure: true };
}

export function snippet(id: SnippetId, c: Creds, alias = "kild"): string {
  const { host, secure } = hostOf(c.endpoint);
  switch (id) {
    case "env":
      return [
        `AWS_ENDPOINT_URL_S3=${c.endpoint}`,
        `AWS_REGION=${c.region}`,
        `AWS_ACCESS_KEY_ID=${c.accessKeyId}`,
        `AWS_SECRET_ACCESS_KEY=${secret(c)}`,
        `S3_BUCKET=${c.bucket}`,
      ].join("\n");
    case "aws-js":
      return `import { S3Client, PutObjectCommand } from "@aws-sdk/client-s3";

const s3 = new S3Client({
  endpoint: process.env.AWS_ENDPOINT_URL_S3 ?? "${c.endpoint}",
  region: process.env.AWS_REGION ?? "${c.region}",
  forcePathStyle: true, // Kild's gateway is path-style unless s3.gateway.host is set
  credentials: {
    accessKeyId: process.env.AWS_ACCESS_KEY_ID ?? "${c.accessKeyId}",
    secretAccessKey: process.env.AWS_SECRET_ACCESS_KEY!,
  },
});

await s3.send(new PutObjectCommand({ Bucket: "${c.bucket}", Key: "hello.txt", Body: "Hello from Kild" }));`;
    case "boto3":
      return `import os
import boto3

s3 = boto3.client(
    "s3",
    endpoint_url=os.environ.get("AWS_ENDPOINT_URL_S3", "${c.endpoint}"),
    region_name=os.environ.get("AWS_REGION", "${c.region}"),
    aws_access_key_id=os.environ.get("AWS_ACCESS_KEY_ID", "${c.accessKeyId}"),
    aws_secret_access_key=os.environ["AWS_SECRET_ACCESS_KEY"],
)

s3.put_object(Bucket="${c.bucket}", Key="hello.txt", Body=b"Hello from Kild")`;
    case "go":
      return `client, err := minio.New("${host}", &minio.Options{
	Creds:  credentials.NewStaticV4(os.Getenv("AWS_ACCESS_KEY_ID"), os.Getenv("AWS_SECRET_ACCESS_KEY"), ""),
	Secure: ${secure},
	Region: "${c.region}",
	BucketLookup: minio.BucketLookupPath,
})
if err != nil {
	log.Fatal(err)
}
_, err = client.PutObject(ctx, "${c.bucket}", "hello.txt", strings.NewReader("Hello from Kild"), -1, minio.PutObjectOptions{})`;
    case "rclone":
      return `# ~/.config/rclone/rclone.conf, then: rclone ls ${alias}:${c.bucket}
[${alias}]
type = s3
provider = Other
endpoint = ${c.endpoint}
region = ${c.region}
access_key_id = ${c.accessKeyId}
secret_access_key = ${secret(c)}
force_path_style = true`;
    case "mc":
      return `mc alias set ${alias} ${c.endpoint} ${c.accessKeyId} '${secret(c)}' --api S3v4 --path on
mc ls ${alias}/${c.bucket}
mc cp ./file.txt ${alias}/${c.bucket}/file.txt`;
    case "curl":
      return `# Upload (curl 7.75+ signs with SigV4 itself)
curl --aws-sigv4 "aws:amz:${c.region}:s3" --user "${c.accessKeyId}:${secret(c)}" \\
  -T ./file.txt "${c.endpoint.replace(/\/$/, "")}/${c.bucket}/file.txt"

# Share: a presigned link that works for an hour without credentials
url=$(aws s3 presign "s3://${c.bucket}/file.txt" --endpoint-url "${c.endpoint}" --region "${c.region}" --expires-in 3600)
curl -fSL "$url" -o file.txt`;
  }
}
