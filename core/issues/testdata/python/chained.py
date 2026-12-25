class ConfigError(Exception):
    pass


def read(env):
    return env["DATABASE_URL"]


def start():
    try:
        read({})
    except KeyError:
        raise ConfigError("the database is not configured")


start()
