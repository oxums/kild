<?php
// A Kild function. handle answers HTTP (Triggers -> HTTP shows its URL),
// scheduled runs on its schedules, queue gets batches from its queues.
// Variables you set on the function arrive in getenv().

function handle(): void
{
    $name = $_GET['name'] ?? 'world';
    $path = parse_url($_SERVER['REQUEST_URI'], PHP_URL_PATH);
    error_log("Hello $name from $path");
    header('Content-Type: application/json');
    echo json_encode(['message' => "Hello, $name!", 'at' => date(DATE_ATOM)]);
}

function scheduled(array $event): void
{
    error_log("Scheduled run ({$event['cron']})");
}

function queue(array $batch): array
{
    foreach ($batch['messages'] as $message) {
        error_log("{$batch['queue']}: " . json_encode($message['body']));
    }
    return []; // the ids of messages to deliver again later
}
