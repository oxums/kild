// Bucket actions (canvas.addBucket, bucket.*), registered once at import. The
// bucket's context menu, its panel and the palette all run these, so every
// surface does the same thing (docs/12-ui-ux.md principle 2).
import { AppWindow, Archive, ArchiveRestore, Code, Copy, Eraser, FileX2, FolderOpen, Gauge, Globe, KeyRound, Link2, Lock, Plug, RefreshCw, Settings, ShieldCheck, Trash2, Upload } from "lucide-react";
import { registerActions, type Action, type ActionCtx } from "@/actions/registry";
import { canvasHandle } from "@/canvas/handle";
import { resourceOf } from "@/canvas/ops";
import { ago } from "@/lib/format";
import { signal } from "@/panel/panel-store";
import { openContextMenu } from "@/ui/context-menu";
import { toast } from "@/ui/toast";
import { buckets } from "./api";
import { pickFiles } from "./objects/upload";
import { addBucket, configOf, copyField, copySnippet, deleteBucket, emptyBucket, eraseBucket, restoreBucket, rotateKeys, setPublic } from "./ops";
import { bucketOf } from "./queries";

const canvas = () => canvasHandle.get();
const env = (c: ActionCtx) => c.envId ?? canvas()?.envId ?? "";
const id = (c: ActionCtx) => c.targets[0] ?? "";
const isBucket = (c: ActionCtx) => c.targets.length === 1 && resourceOf(env(c), id(c))?.kind === "bucket";
const needCanvas = (c: ActionCtx) => (c.view !== "canvas" || !canvas() ? "Open the canvas first" : false);
const needBucket = (c: ActionCtx) => needCanvas(c) || (isBucket(c) ? false : "Select a bucket first");
/** Needs the bucket to exist on the storage (deployed, not deleted). */
const needLive = (c: ActionCtx) => {
  const no = needBucket(c);
  if (no) return no;
  const b = bucketOf(env(c), id(c));
  if (!b) return "Deploy the bucket first";
  return b.deletedAt ? "Deleted: restore it first" : false;
};
const open = (c: ActionCtx, tab: string) => canvas()?.openResource(id(c), tab);

const actions: Action[] = [
  {
    id: "canvas.addBucket",
    title: "Add bucket",
    group: "Canvas",
    icon: Archive,
    keywords: ["s3", "object storage", "files", "r2", "minio", "storage", "blob", "new"],
    disabled: needCanvas,
    run: (c) => addBucket(env(c)),
  },
  {
    id: "canvas.restoreBucket",
    title: "Restore a deleted bucket…",
    group: "Canvas",
    icon: ArchiveRestore,
    keywords: ["undelete", "grace", "bucket", "s3"],
    disabled: needCanvas,
    run: async (c) => {
      const e = env(c);
      let list;
      try {
        list = (await buckets.list(e)).filter((b) => b.deletedAt);
      } catch (err) {
        return toast({ title: "Couldn't list buckets", description: err instanceof Error ? err.message : String(err), tone: "danger" });
      }
      if (!list.length) return toast({ title: "No deleted buckets", description: "Deleted buckets can be restored until their grace period (s3.buckets.delete_grace) ends. None is in it now.", tone: "info" });
      openContextMenu({ clientX: innerWidth / 2 - 140, clientY: innerHeight / 3 }, [
        { kind: "label", label: "Deleted buckets" },
        ...list.map((b) => ({
          kind: "item" as const,
          label: `${b.name} · deleted ${ago(b.deletedAt!)}${b.restoreUntil ? `, kept until ${new Date(b.restoreUntil).toLocaleDateString()}` : ""}`,
          icon: ArchiveRestore,
          onSelect: () => void restoreBucket(e, b.id),
        })),
      ]);
    },
  },
  { id: "bucket.open", title: "Open", group: "Bucket", icon: AppWindow, when: () => false, disabled: needBucket, run: (c) => open(c, "objects") },
  { id: "bucket.browse", title: "Browse objects", group: "Bucket", icon: FolderOpen, keywords: ["files", "list", "explorer"], disabled: needBucket, run: (c) => open(c, "objects") },
  {
    id: "bucket.upload",
    title: "Upload files…",
    group: "Bucket",
    icon: Upload,
    keywords: ["put", "add files"],
    disabled: needLive,
    run: (c) => {
      open(c, "objects");
      return pickFiles(env(c), id(c), "");
    },
  },
  { id: "bucket.copyName", title: "Copy S3 bucket name", group: "Bucket", icon: Copy, disabled: needLive, run: (c) => copyField(env(c), id(c), "s3Name") },
  { id: "bucket.copyEndpoint", title: "Copy S3 endpoint", group: "Bucket", icon: Link2, disabled: needLive, run: (c) => copyField(env(c), id(c), "endpoint") },
  { id: "bucket.copyKeyId", title: "Copy ACCESS_KEY_ID", group: "Bucket", icon: KeyRound, disabled: needLive, run: (c) => copyField(env(c), id(c), "accessKeyId") },
  { id: "bucket.copyEnv", title: "Copy bucket .env snippet", group: "Bucket", icon: Code, keywords: ["environment", "credentials", "aws"], disabled: needLive, run: (c) => copySnippet(env(c), id(c), "env") },
  {
    id: "bucket.newKey",
    title: "New key…",
    group: "Bucket",
    icon: KeyRound,
    keywords: ["access key", "credentials", "token"],
    disabled: needLive,
    run: (c) => {
      open(c, "keys");
      signal("bucket.newKey");
    },
  },
  { id: "bucket.rotate", title: "Rotate keys", group: "Bucket", icon: RefreshCw, keywords: ["credentials", "secret"], disabled: needLive, run: (c) => rotateKeys(env(c), id(c)) },
  { id: "bucket.usage", title: "Bucket usage", group: "Bucket", icon: Gauge, disabled: needBucket, run: (c) => open(c, "usage") },
  { id: "bucket.connect", title: "Connect to bucket", group: "Bucket", icon: Plug, keywords: ["snippet", "sdk", "boto3", "rclone", "mc", "variables"], disabled: needBucket, run: (c) => open(c, "connect") },
  { id: "bucket.settings", title: "Bucket settings", group: "Bucket", icon: Settings, keywords: ["max size", "public", "quota"], disabled: needBucket, run: (c) => open(c, "settings") },
  { id: "bucket.access", title: "Bucket access and CORS", group: "Bucket", icon: ShieldCheck, keywords: ["public", "private", "anonymous", "cors", "origins", "listing", "policy"], disabled: needBucket, run: (c) => open(c, "access") },
  {
    id: "bucket.makePublic",
    title: "Make bucket public…",
    group: "Bucket",
    icon: Globe,
    keywords: ["public read", "anonymous", "share"],
    disabled: (c) => needBucket(c) || (configOf(env(c), id(c)).publicRead ? "Already public" : false),
    run: (c) => void setPublic(env(c), id(c), true),
  },
  {
    id: "bucket.makePrivate",
    title: "Make bucket private",
    group: "Bucket",
    icon: Lock,
    keywords: ["public read", "anonymous"],
    disabled: (c) => needBucket(c) || (configOf(env(c), id(c)).publicRead ? false : "Already private"),
    run: (c) => void setPublic(env(c), id(c), false),
  },
  {
    id: "bucket.copyPublicUrl",
    title: "Copy bucket public URL",
    group: "Bucket",
    icon: Globe,
    disabled: (c) => needLive(c) || (bucketOf(env(c), id(c))?.publicUrls?.length ? false : "Not public: make it public in Access and deploy"),
    run: (c) => copyField(env(c), id(c), "publicUrl"),
  },
  { id: "bucket.empty", title: "Empty bucket…", group: "Bucket", icon: Eraser, danger: true, keywords: ["delete all objects", "clear"], disabled: needLive, run: (c) => emptyBucket(env(c), id(c)) },
  { id: "bucket.delete", title: "Delete bucket…", group: "Bucket", icon: Trash2, danger: true, disabled: (c) => needBucket(c) || (bucketOf(env(c), id(c))?.deletedAt ? "Already deleted" : false), run: (c) => deleteBucket(env(c), id(c)) },
  {
    id: "bucket.restore",
    title: "Restore",
    group: "Bucket",
    icon: ArchiveRestore,
    disabled: (c) => needBucket(c) || (bucketOf(env(c), id(c))?.deletedAt ? false : "Not deleted"),
    run: (c) => restoreBucket(env(c), id(c)),
  },
  {
    id: "bucket.erase",
    title: "Erase now…",
    group: "Bucket",
    icon: FileX2,
    danger: true,
    keywords: ["delete data", "purge", "grace period"],
    disabled: (c) => needBucket(c) || (bucketOf(env(c), id(c))?.deletedAt ? false : "Only a deleted bucket can be erased"),
    run: (c) => eraseBucket(env(c), id(c)),
  },
];

registerActions(actions);
