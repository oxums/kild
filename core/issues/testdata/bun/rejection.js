class PaymentError extends Error {
  constructor(m) {
    super(m);
    this.name = "PaymentError";
    this.code = "card_declined";
  }
}
async function charge() {
  await new Promise((r) => setTimeout(r, 5));
  throw new PaymentError("charge failed\norder 1234 stays open");
}
async function main() {
  await charge();
}
main();
