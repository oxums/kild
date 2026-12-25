import logging as log

log.basicConfig(format="%(asctime)s %(levelname)s %(name)s: %(message)s")


def charge():
    return 1 / 0


try:
    charge()
except ZeroDivisionError as e:
    log.error("payment failed: %s", e, exc_info=True)
log.error("payment failed: PaymentError: card declined")
log.error("payment failed: PaymentError: card declined")
