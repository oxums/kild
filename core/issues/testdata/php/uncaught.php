<?php
function charge(int $cents): void {
    if ($cents < 0) {
        throw new InvalidArgumentException("amount must be positive");
    }
}
function checkout(): void {
    charge(-5);
}
checkout();
