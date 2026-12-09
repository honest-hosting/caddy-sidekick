<?php
/**
 * Plugin Name:     Caddy Sidekick Vary
 * Description:     Declares per-URL cookie variants to Sidekick with X-Sidekick-Vary.
 * Version:         0.1.0
 *
 * Contract (see "Respecting Vary" in the Sidekick README):
 *
 * - Sidekick keeps the LAST declaration it saw for a URL. Every response for a URL
 *   that varies must carry the declaration, including responses to visitors who do
 *   not have the cookie. A response without it resets the URL to unvaried, and that
 *   response is then served to cookie holders too.
 * - Decide what to declare from what the page IS (is_woocommerce(), is_cart(), a
 *   template), never from whether this visitor has the cookie.
 * - Use this for shared preference cookies (currency, region, language). Session and
 *   identity cookies belong in cache_key_cookies, which keeps responses private.
 *
 * Two ways to declare:
 *
 *   // Site-wide: every page varies on these cookies.
 *   add_filter('sidekick_vary_cookies', function ($cookies) {
 *       $cookies[] = 'aelia_cs_selected_currency';
 *       return $cookies;
 *   });
 *
 *   // Per page type: call before output starts (template_redirect or earlier).
 *   add_action('template_redirect', function () {
 *       if (function_exists('is_woocommerce') && is_woocommerce()) {
 *           sidekick_vary_on_cookies(['woocommerce_currency']);
 *       }
 *   });
 *
 * Names match like cache_key_cookies: exact, or a prefix ending in "*".
 */
if (!defined('ABSPATH')) {
    exit;
}

/**
 * Cookie names (or "prefix*" patterns) declared for the current request.
 *
 * @param string[]|null $add Names to add, or null to read.
 * @return string[]
 */
function sidekick_vary_request_cookies($add = null) {
    static $cookies = [];
    if (is_array($add)) {
        $cookies = array_merge($cookies, $add);
    }
    return $cookies;
}

/**
 * Declare that the current response varies on the value of the given cookies.
 *
 * @param string|string[] $cookies Cookie names, or prefixes ending in "*".
 */
function sidekick_vary_on_cookies($cookies) {
    sidekick_vary_request_cookies((array) $cookies);
    // Late callers (after template_redirect) still get the header if output has
    // not started.
    if (did_action('template_redirect')) {
        sidekick_send_vary_header();
    }
}

/**
 * Validated, de-duplicated, sorted list of declared cookies for this response.
 *
 * @return string[]
 */
function sidekick_vary_cookie_list() {
    $cookies = apply_filters('sidekick_vary_cookies', []);
    $cookies = array_merge((array) $cookies, sidekick_vary_request_cookies());

    $valid = [];
    foreach ($cookies as $cookie) {
        $cookie = trim((string) $cookie);
        // RFC 9110 token, optionally ending in a single "*" (never a bare "*").
        if (preg_match('/^[A-Za-z0-9!#$%&\'+.^_`|~-]+\*?$/', $cookie)) {
            $valid[$cookie] = true;
        }
    }
    $valid = array_keys($valid);
    sort($valid, SORT_STRING);
    return $valid;
}

/**
 * Emit X-Sidekick-Vary for the declared cookies, replacing any earlier value.
 */
function sidekick_send_vary_header() {
    if (headers_sent()) {
        return;
    }
    $cookies = sidekick_vary_cookie_list();
    if (!$cookies) {
        header_remove('X-Sidekick-Vary');
        return;
    }
    $items = array_map(function ($cookie) {
        return 'cookie=' . $cookie;
    }, $cookies);
    header('X-Sidekick-Vary: ' . implode(',', $items), true);
}

// One place emits the header. send_headers covers every front-end request with the
// site-wide list; template_redirect (last) runs once the query is known, so page-type
// declarations are included before any output.
add_action('send_headers', 'sidekick_send_vary_header', PHP_INT_MAX);
add_action('template_redirect', 'sidekick_send_vary_header', PHP_INT_MAX);
