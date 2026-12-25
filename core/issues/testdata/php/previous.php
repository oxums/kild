<?php
function connect(): void {
    throw new RuntimeException("host is not set");
}
function load(): void {
    try {
        connect();
    } catch (RuntimeException $e) {
        throw new LogicException("loading orders failed", 0, $e);
    }
}
load();
