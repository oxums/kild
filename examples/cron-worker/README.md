# cron-worker

A nightly cron job (`kind: cron`, `cronSchedule: 0 3 * * *`, UTC) that enqueues work, a queue worker with two replicas that processes it, and Redis between them. Both reference `${{ redis.REDIS_URL }}`; the Redis password is generated on the first apply and kept.

```sh
kild apply --create-project --create-environments --deploy
kild pull && kild plan                              # no changes
```
