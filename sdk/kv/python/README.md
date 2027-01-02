# kild-kv

Client for [Kild](https://github.com/oxums/kild) key-value stores: get, put, compare-and-set, list, bulk, counters and watch. Standard library only, Python 3.9 or newer.

```sh
pip install kild-kv
```

Connect your service to the store on the canvas and deploy. Kild then sets `SESSIONS_KV_URL` and `SESSIONS_KV_TOKEN` for a store named `sessions`.

```python
from kild_kv import KV, KVError

kv = KV.from_env("sessions")
kv.put("user/42", {"name": "Ada"}, ttl=3600)
e = kv.get("user/42")  # None when missing or expired
try:
    kv.put("user/42", {"name": "Ada L."}, if_version=e.version)
except KVError as err:
    if not err.version_mismatch:
        raise  # a mismatch means somebody else wrote it: read again
kv.incr("hits/today", 1, ttl=86400)
for k in kv.iter_keys(prefix="user/"):
    print(k.key)
```

[Options, retries, watch and every error](https://github.com/oxums/kild/tree/master/sdk/kv#readme)
