#!/bin/bash
# Records what the current releases of Sentry's SDKs send, for TestRecordedEnvelopes: small programs that
# throw, against recorder.py on this machine. Nothing is sent anywhere else. Needs node, python3, go, java
# with Maven, php with Composer and ruby, as GitHub's runners have them.
#
#   bash record.sh <empty folder>     then copy what is new over ../recorded
set -euxo pipefail
here=$(cd "$(dirname "$0")" && pwd)
out=$(mkdir -p "$1" && cd "$1" && pwd)
export SENTRY_DSN=http://0123456789abcdef0123456789abcdef@127.0.0.1:9797/1234567890
python3 "$here/recorder.py" 9797 "$out" & rec=$!
trap 'kill $rec' EXIT
sleep 1
name() { curl -fsS "http://127.0.0.1:9797/name/$1" >/dev/null; }
work=$(mktemp -d)

# ---- browser: a Vite app in Chromium, with its source map ----
mkdir -p "$work/web/src" && cd "$work/web"
npm init -y >/dev/null
npm i --no-audit --no-fund @sentry/browser vite typescript playwright >/dev/null
cat > index.html <<'H'
<!doctype html><title>shop</title><button id="buy">Buy</button><script type="module" src="/src/main.ts"></script>
H
cat > src/cart.ts <<'H'
export interface Item { name: string; price?: { amount: number } }

export function totalOf(items: Item[]): number {
  let sum = 0
  for (const item of items) {
    sum += item.price!.amount // the one that has no price throws
  }
  return sum
}
H
cat > src/main.ts <<'H'
import * as Sentry from '@sentry/browser'
import { totalOf } from './cart'

Sentry.init({ dsn: import.meta.env.VITE_DSN, tracesSampleRate: 1 })

function checkout(): void {
  console.log('checkout of cart 7')
  document.title = String(totalOf([{ name: 'tea', price: { amount: 3 } }, { name: 'cup' }]))
}
document.getElementById('buy')!.addEventListener('click', checkout)
void fetch('/api/cart?token=secret-token')
H
cat > vite.config.js <<'H'
export default { build: { sourcemap: true, rollupOptions: { output: { manualChunks: (id) => (id.includes('node_modules') ? 'vendor' : undefined) } } } }
H
VITE_DSN=$SENTRY_DSN npx vite build
npx playwright install --with-deps chromium >/dev/null
npx vite preview --port 4179 --strictPort & web=$!
sleep 3
name browser
cat > go.mjs <<'H'
import { chromium } from 'playwright'
const b = await chromium.launch()
const p = await b.newPage()
await p.goto('http://localhost:4179/?email=ada@example.com#top')
await p.waitForTimeout(500)
await p.click('#buy')
await p.waitForTimeout(2500)
await p.goto('about:blank')
await p.waitForTimeout(500)
await b.close()
H
node go.mjs
kill $web
cp dist/assets/index-*.js dist/assets/index-*.js.map "$out/"
node -p '"browser " + require("./node_modules/@sentry/browser/package.json").version' >> "$out/VERSIONS"

# ---- Node ----
mkdir "$work/node" && cd "$work/node" && npm init -y >/dev/null && npm i --no-audit --no-fund @sentry/node >/dev/null
cat > server.js <<'H'
const Sentry = require('@sentry/node')
Sentry.init({ dsn: process.env.SENTRY_DSN })
function findUser(users, id) {
  return users[id].name
}
console.log('looking for a user')
setTimeout(() => findUser({}, 7), 50)
H
name node
node server.js || true
node -p '"node " + require("./node_modules/@sentry/node/package.json").version' >> "$out/VERSIONS"

# ---- Python: gzip, and Brotli when that package is there ----
mkdir "$work/python" && cd "$work/python" && python3 -m venv v && v/bin/pip -q install sentry-sdk
cat > app.py <<'H'
import logging
import sentry_sdk

sentry_sdk.init()


def price(cart):
    try:
        return cart["total"]
    except KeyError as e:
        raise ValueError("cart 7 has no total") from e


logging.warning("about to fail")
price({})
H
name python
v/bin/python app.py || true
v/bin/pip -q install brotli
name python-br
v/bin/python app.py || true
echo "python $(v/bin/pip show sentry-sdk | sed -n 's/^Version: //p')" >> "$out/VERSIONS"

# ---- Go ----
mkdir "$work/go" && cd "$work/go" && go mod init example.com/shop
cat > main.go <<'H'
package main

import (
	"errors"
	"fmt"
	"time"

	"github.com/getsentry/sentry-go"
)

var errNoTotal = errors.New("cart has no total")

func price(id int) error { return fmt.Errorf("cart %d: %w", id, errNoTotal) }

func crash(users map[int]*struct{ Name string }) { fmt.Println(users[7].Name) }

func main() {
	if err := sentry.Init(sentry.ClientOptions{AttachStacktrace: true}); err != nil {
		panic(err)
	}
	defer sentry.Flush(5 * time.Second)
	sentry.CaptureException(price(7))
	defer sentry.Recover()
	crash(nil)
}
H
go mod tidy
name go
go run .
echo "go $(go list -m -f '{{.Version}}' github.com/getsentry/sentry-go)" >> "$out/VERSIONS"

# ---- PHP ----
mkdir "$work/php" && cd "$work/php" && composer -q require --no-interaction sentry/sentry
cat > app.php <<'H'
<?php
require 'vendor/autoload.php';
\Sentry\init(['dsn' => getenv('SENTRY_DSN')]);
class Cart {
    public function total(): int {
        throw new RuntimeException('cart 7 has no total', 3, new LogicException('no price'));
    }
}
(new Cart())->total();
H
name php
php app.php || true
echo "php $(composer show sentry/sentry | sed -n 's/^versions : \* //p')" >> "$out/VERSIONS"

# ---- Ruby ----
mkdir "$work/ruby" && cd "$work/ruby" && export GEM_HOME=$work/ruby/gems && gem install -q --no-document sentry-ruby
cat > app.rb <<'H'
require 'sentry-ruby'
Sentry.init { |c| c.background_worker_threads = 0 }
class Cart
  def total
    prices = nil
    prices.sum
  end
end
begin
  Cart.new.total
rescue => e
  Sentry.capture_exception(e)
end
H
name ruby
ruby app.rb
echo "ruby $(gem list sentry-ruby -e | sed 's/.*(\(.*\))/\1/')" >> "$out/VERSIONS"

# ---- Java ----
mkdir -p "$work/java/src/main/java/com/acme" && cd "$work/java"
ver=$(curl -fsS https://repo1.maven.org/maven2/io/sentry/sentry/maven-metadata.xml | sed -n 's:.*<release>\(.*\)</release>.*:\1:p')
curl -fsSo sentry.jar "https://repo1.maven.org/maven2/io/sentry/sentry/$ver/sentry-$ver.jar"
cat > src/main/java/com/acme/Shop.java <<'H'
package com.acme;

import io.sentry.Sentry;

public class Shop {
  static int total(String cart) {
    try {
      return Integer.parseInt(cart);
    } catch (NumberFormatException e) {
      throw new IllegalStateException("cart 7 has no total", e);
    }
  }

  public static void main(String[] args) {
    Sentry.init(o -> o.setDsn(System.getenv("SENTRY_DSN")));
    try {
      total("tea");
    } catch (RuntimeException e) {
      Sentry.captureException(e);
    }
    Sentry.close();
  }
}
H
javac -cp sentry.jar -d classes src/main/java/com/acme/Shop.java
name java
java -cp sentry.jar:classes com.acme.Shop
echo "java $ver" >> "$out/VERSIONS"

ls -la "$out"
cat "$out/VERSIONS"
