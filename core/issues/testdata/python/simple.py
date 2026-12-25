import json


def parse(body):
    return json.loads(body)["user"]


def handle():
    return parse("{}")


handle()
