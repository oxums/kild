# kild-queue

Client for [Kild](https://github.com/oxums/kild) queues: publish, pull, ack and a consume loop. Standard library only, Python 3.9 or newer.

```sh
pip install kild-queue
```

Connect your service to the queue on the canvas and deploy. Kild then sets `ORDERS_QUEUE_URL` and `ORDERS_QUEUE_TOKEN` for a queue named `orders`.

```python
import threading
from kild_queue import Queue

q = Queue.from_env("orders")
q.publish({"order": 42}, group="customer-7")

stop = threading.Event()
q.consume(lambda m: print(m.json()), concurrency=4, stop=stop)
```

A message can arrive twice, so write handlers that may run again.

[Options, delivery and every error](https://github.com/oxums/kild/tree/master/sdk/queue#readme)
