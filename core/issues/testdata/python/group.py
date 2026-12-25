def charge(order):
    raise ValueError("order %d has no price" % order)


def run():
    errors = []
    for order in (1, 2):
        try:
            charge(order)
        except ValueError as e:
            errors.append(e)
    raise ExceptionGroup("charging failed", errors)


run()
