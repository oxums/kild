<?php
// testdata/README.md in PHP.

function out(string $line): void
{
    file_put_contents('php://stderr', "$line\n");
}

function handle(): void
{
    $path = parse_url($_SERVER['REQUEST_URI'], PHP_URL_PATH);
    out("called $path");
    switch ($path) {
        case '/headers':
            http_response_code(201);
            header('Content-Type: text/plain');
            header('X-One: 1');
            header('Set-Cookie: a=1');
            header('Set-Cookie: b=2', false);
            echo 'made';
            break;
        case '/empty':
            http_response_code(204);
            break;
        case '/throw':
            throw new RuntimeException('boom');
        case '/stream':
        case '/cut':
            header('Content-Type: text/plain');
            echo "one\n";
            ob_flush();
            flush();
            usleep($path === '/cut' ? 100_000 : 1_000_000);
            if ($path === '/cut') {
                throw new RuntimeException('cut here');
            }
            echo "two\n";
            break;
        case '/slow':
            usleep(1_000_000);
            echo 'done';
            break;
        default:
            header('Content-Type: application/json');
            echo json_encode([
                'method' => $_SERVER['REQUEST_METHOD'],
                'path' => $path,
                'query' => $_SERVER['QUERY_STRING'] ?? '',
                'body' => file_get_contents('php://input'),
                'trigger' => $_SERVER['HTTP_X_KILD_TRIGGER'] ?? getallheaders()['X-Kild-Trigger'] ?? null,
                'token' => getenv('KILD_TRIGGER_TOKEN') ?: null,
                'greeting' => getenv('GREETING'),
            ]);
    }
}

function scheduled(array $event): bool
{
    out("scheduled {$event['cron']} {$event['scheduledTime']}");
    if ($event['cron'] === 'throw') {
        throw new RuntimeException('boom');
    }
    if ($event['cron'] === 'exit') {
        exit('no database');
    }
    return $event['cron'] !== 'no-retry';
}

function queue(array $batch): array
{
    $retry = [];
    foreach ($batch['messages'] as $message) {
        out("message {$message['id']} {$message['attempts']} of {$batch['queue']}");
        if (!empty($message['body']['throw'])) {
            throw new RuntimeException('boom');
        }
        if (!empty($message['body']['retry'])) {
            $retry[] = $message['id'];
        }
    }
    return $retry;
}
