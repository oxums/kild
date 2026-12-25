function findUser(id) {
  const users = { 1: { name: "Ada" } };
  return users[id].name;
}
function handle(id) {
  return findUser(id);
}
console.log("listening on :3000");
handle(7);
