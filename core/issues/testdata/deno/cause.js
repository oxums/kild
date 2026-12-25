function connect() {
  throw new TypeError("host is not set");
}
function load() {
  try {
    connect();
  } catch (e) {
    throw new Error("loading orders failed", { cause: e });
  }
}
try {
  load();
} catch (e) {
  console.error(e);
}
