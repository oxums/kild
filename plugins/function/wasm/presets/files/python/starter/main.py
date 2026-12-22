# A Kild function. fetch answers HTTP (Triggers -> HTTP shows its URL),
# scheduled runs on its schedules, queue gets batches from its queues.
# Variables you set on the function arrive in env. Functions may be async.
from urllib.parse import parse_qs, urlsplit

from kild import Response


def fetch(request, env, ctx):
    url = urlsplit(request.url)
    name = parse_qs(url.query).get("name", ["world"])[0]
    print(f"Hello {name} from {url.path}")
    return Response.json({"message": f"Hello, {name}!"})


def scheduled(event, env, ctx):
    print(f"Scheduled run ({event.cron})")


def queue(batch, env, ctx):
    for message in batch.messages:
        print(f"{batch.queue} {message.id}: {message.body}")
        message.ack()  # message.retry() delivers it again later
