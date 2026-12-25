<?php
class Cart {
    public function add(int $id): int { return $id; }
}
function handle(Cart $c): void {
    $c->add("abc");
}
handle(new Cart());
