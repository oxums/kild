<?php
// Kild's PHP function shim (f/source). Apache sends every request here
// (apache.conf). An ordinary one runs the user's page (KILD_ENTRY) as PHP always
// does, and then handle() if the page defines it. A request with x-kild-trigger
// and the function's trigger token calls the page's scheduled() or queue().
// ../README.md is the protocol.

final class KildShim
{
    private const HANDLERS = ['schedule' => 'scheduled', 'queue' => 'queue'];
    private const FATAL = E_ERROR | E_PARSE | E_CORE_ERROR | E_COMPILE_ERROR | E_USER_ERROR | E_RECOVERABLE_ERROR;

    private static string $kind = '';
    /** What a trigger is answered with: status, content type, body, headers. Null until its handler returned. */
    private static ?array $answer = null;
    private static bool $called = false;
    private static bool $answered = false;

    /** The user's page. */
    public static function page(): string
    {
        return getenv('KILD_ENTRY');
    }

    /** Prepares the request; true when it is one of Kild's triggers. */
    public static function begin(): bool
    {
        $kind = $_SERVER['KILD_TRIGGER'] ?? '';
        $key = $_SERVER['KILD_TRIGGER_KEY'] ?? '';
        $hash = (string) getenv('KILD_TRIGGER_SHA256');
        // From here on the page's own code runs: it sees a request for itself.
        foreach (['KILD_TRIGGER', 'KILD_TRIGGER_KEY'] as $name) {
            unset($_SERVER[$name]);
            apache_setenv($name, '');
        }
        $script = substr(self::page(), strlen($_SERVER['DOCUMENT_ROOT']));
        $_SERVER['SCRIPT_NAME'] = $_SERVER['PHP_SELF'] = $script;
        $_SERVER['SCRIPT_FILENAME'] = self::page();
        chdir(dirname(self::page()));

        if ($kind === '' || $hash === '' || !hash_equals($hash, hash('sha256', $key))) {
            return false;
        }
        self::$kind = $kind;
        $handler = self::HANDLERS[$kind] ?? null;
        if ($handler === null) {
            self::problem(400, 'Unknown trigger', "x-kild-trigger $kind is not one of schedule, queue.");
            exit;
        }
        if (!in_array($handler, explode(',', (string) getenv('KILD_HANDLERS')), true)) {
            self::missing($handler);
            exit;
        }
        ob_start([self::class, 'log'], 1); // a trigger has no reader: what the page prints goes to the log
        return true;
    }

    /** Calls the trigger's handler. The page has run and defined it. */
    public static function call(): void
    {
        $handler = self::HANDLERS[self::$kind];
        if (!function_exists($handler)) {
            self::missing($handler);
            return;
        }
        $body = json_decode(file_get_contents('php://input'), true);
        if (json_last_error() === JSON_ERROR_DEPTH) { // as an empty batch its messages would be lost
            throw new LengthException("the trigger's JSON is nested deeper than 512 levels, send a flatter message");
        }
        $body = is_array($body) ? $body : [];
        $now = (int) (microtime(true) * 1000);
        self::$called = true;
        if (self::$kind === 'schedule') {
            $retry = scheduled([
                'cron' => self::text($body['cron'] ?? ''),
                'scheduledTime' => self::number($body['scheduledTime'] ?? null, $now),
            ]);
            self::$answer = [204, null, '', ['x-kild-retry: ' . ($retry === false ? 'false' : 'true')]];
            return;
        }
        $messages = [];
        foreach (is_array($body['messages'] ?? null) ? $body['messages'] : [] as $message) {
            if (is_array($message)) {
                $messages[] = [
                    'id' => self::text($message['id'] ?? ''),
                    'body' => $message['body'] ?? null,
                    'attempts' => self::number($message['attempts'] ?? null, 1),
                    'timestamp' => self::number($message['timestamp'] ?? null, $now),
                ];
            }
        }
        $retry = queue(['queue' => self::text($body['queue'] ?? ''), 'messages' => $messages]);
        $ids = array_values(array_unique(array_map('strval', array_filter(is_array($retry) ? $retry : [], 'is_scalar'))));
        self::$answer = [200, 'application/json', self::json(['retry' => $ids]), []];
    }

    /** The exception handler. A page that sets its own replaces it, as usual. */
    public static function fail(Throwable $e): void
    {
        self::log("PHP Fatal error:  Uncaught $e\n");
        self::failed($e::class . ': ' . $e->getMessage());
    }

    /** The shutdown function: fatal errors end here, and so does every trigger. */
    public static function end(): void
    {
        if (self::$answered) {
            return;
        }
        $error = error_get_last();
        if ($error !== null && ($error['type'] & self::FATAL)) { // PHP has logged it
            ini_set('memory_limit', '-1'); // it may be what ran out
            self::failed('Fatal error: ' . strtok($error['message'], "\n"));
        } elseif (self::$answer !== null) {
            self::reply(...self::$answer);
        } elseif (self::$called) { // "or die()": nobody knows what it did, so it did not succeed
            self::failed(self::HANDLERS[self::$kind] . '() called exit or die instead of returning');
        } elseif (self::$kind !== '') {
            $handler = self::HANDLERS[self::$kind];
            self::problem(500, 'The page ended too early', basename(self::page()) . " called exit or die before Kild could call $handler(). "
                . 'Move the code that answers HTTP into function handle(): it is not called for triggers.');
        }
    }

    /** Writes to the log; also what stands behind echo in a trigger. */
    public static function log(string $text): string
    {
        if ($text !== '') {
            file_put_contents('php://stderr', $text);
        }
        return '';
    }

    private static function failed(string $what): void
    {
        if (headers_sent()) {
            // Part of the answer is out. Apache would end it properly, as if it were
            // whole, so this worker dies and the connection with it. Apache starts another.
            posix_kill(getmypid(), 9);
        }
        self::problem(500, 'The function threw', "$what. The stack trace is in the function's logs.");
    }

    private static function missing(string $handler): void
    {
        [$has, $argument, $trigger] = $handler === 'queue' ? ['consumes a queue', '$batch', 'queue trigger'] : ['has a schedule', '$event', 'schedule'];
        self::problem(501, "No $handler handler", "This function $has but " . basename(self::page()) . " defines no $handler(). "
            . "Add one, outside of any namespace: function $handler(array $argument) { ... }, or remove the $trigger.");
    }

    private static function problem(int $status, string $title, string $detail): void
    {
        self::reply($status, 'application/problem+json', self::json(['title' => $title, 'detail' => $detail]), []);
    }

    private static function reply(int $status, ?string $type, string $body, array $headers): void
    {
        self::$answered = true;
        while (ob_get_level() > 0 && ob_end_clean()); // what the page printed for its own answer
        if (!headers_sent()) {
            header_remove();
            http_response_code($status);
            if ($type !== null) {
                $headers[] = "Content-Type: $type";
                $headers[] = 'Content-Length: ' . strlen($body);
            }
            array_map('header', $headers);
        }
        echo $body;
        ob_start([self::class, 'log'], 1); // what the page's shutdown functions still print
    }

    private static function json(array $value): string
    {
        return json_encode($value, JSON_UNESCAPED_SLASHES | JSON_UNESCAPED_UNICODE | JSON_INVALID_UTF8_SUBSTITUTE);
    }

    private static function text(mixed $value): string
    {
        return is_scalar($value) ? (string) $value : '';
    }

    private static function number(mixed $value, int $missing): int
    {
        return is_numeric($value) ? (int) $value : $missing;
    }
}

register_shutdown_function([KildShim::class, 'end']);
set_exception_handler([KildShim::class, 'fail']);

// Out here and not in a method, so that the page's variables are global ones.
if (KildShim::begin()) {
    try { // the page's own exception handler must not make a failed trigger look done
        require_once KildShim::page();
        KildShim::call();
    } catch (Throwable $e) {
        KildShim::fail($e);
    }
} else {
    require_once KildShim::page();
    if (function_exists('handle')) {
        handle();
    }
}
