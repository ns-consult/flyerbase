# Keep previews out of search engines

A preview such as `www--pr-12.preview.example.com` is open to everybody who has the link, search engines included. If one finds the link, an unfinished page can turn up in its results, or a second copy of your site beside the real one.

Every answer at a preview address now has the header `X-Robots-Tag: noindex`. That goes for pages, other files, compressed answers, 304s, redirects, 404s, what a function answers through a rewrite, and a channel with nothing on it or whose time is over. `www--live.preview.example.com` has it too, since it is the same site as the real address.

There is exactly one such header. If the site's own configuration or a function sets another `X-Robots-Tag`, a preview answers with `noindex` all the same.

At the addresses that you set up yourself, such as `www.example.com`, nothing changes, whatever channel they show: no such header is added, and one from your configuration or a function stays as it is.

The site's own `robots.txt` is served as it was deployed. It mustn't be changed to keep search engines out, since they wouldn't see the header then. `flyerbase hosting serve` stays as it is. The docs say that this keeps a page out of the results and isn't a lock.
