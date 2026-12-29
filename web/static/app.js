/* Kaliya Store — app.js
   All Alpine component factories and global helpers live here so Templ
   never has to put JavaScript inside HTML attribute values (which it
   HTML-escapes, breaking Alpine). */

document.addEventListener('alpine:init', function () {

  /* ── Download widget ──────────────────────────────────────────
     Usage: x-data="dlWidget(versionId, totalBytes)"
     The two arguments come from data-version-id and data-total-bytes
     on the wrapper element, read inside init(). */
  Alpine.data('dlWidget', function (versionId, totalBytes) {
    return {
      state: 'idle',
      pct: 0,
      sent: 0,
      total: totalBytes || 0,
      sse: null,

      start: function () {
        if (this.state !== 'idle' && this.state !== 'error') return;
        var self = this;
        var dlid = crypto.randomUUID
          ? crypto.randomUUID()
          : Date.now().toString(36) + Math.random().toString(36).slice(2);

        self.state = 'downloading';
        self.pct = 0;
        self.sent = 0;

        /* Trigger the download via a temporary <a> click */
        var url = '/download/' + versionId + '?dlid=' + encodeURIComponent(dlid);
        var a = document.createElement('a');
        a.href = url;
        a.download = '';
        a.style.display = 'none';
        document.body.appendChild(a);
        a.click();
        setTimeout(function () {
          try { document.body.removeChild(a); } catch (e) {}
        }, 300);

        /* Open SSE to track progress */
        self.sse = new EventSource('/progress/' + encodeURIComponent(dlid));

        self.sse.addEventListener('progress', function (e) {
          var d = JSON.parse(e.data);
          self.pct = d.pct;
          self.sent = d.sent;
          if (d.total) self.total = d.total;
          if (d.done) { self.state = 'done'; self.sse.close(); }
        });

        /* stale = server timed out waiting; download already started → done */
        self.sse.addEventListener('stale', function () {
          self.state = 'done';
          self.sse.close();
        });

        self.sse.addEventListener('done', function () {
          self.state = 'done';
          self.sse.close();
        });

        /* onerror: just close — don't set error state; the download
           browser dialog already appeared */
        self.sse.onerror = function () {
          self.sse.close();
          /* Only mark done if still downloading (R2 redirect case) */
          if (self.state === 'downloading') self.state = 'done';
        };

        /* 90 s safety net */
        setTimeout(function () {
          if (self.state === 'downloading') {
            self.state = 'done';
            if (self.sse) self.sse.close();
          }
        }, 90000);
      },

      fmtMB: function (b) {
        return (b / 1024 / 1024).toFixed(1) + ' MB';
      }
    };
  });

  /* ── Share button ─────────────────────────────────────────────
     Usage: x-data="shareBtn(title)" */
  Alpine.data('shareBtn', function (title) {
    return {
      shared: false,
      share: function () {
        var self = this;
        var url = window.location.href;
        if (navigator.share) {
          navigator.share({ title: title, url: url }).catch(function () {});
        } else {
          navigator.clipboard.writeText(url).then(function () {
            self.shared = true;
            setTimeout(function () { self.shared = false; }, 2000);
          });
        }
      }
    };
  });

  /* ── Copy-to-clipboard button ─────────────────────────────────
     Usage: x-data="copyBtn(text)" */
  Alpine.data('copyBtn', function (text) {
    return {
      copied: false,
      copy: function () {
        var self = this;
        navigator.clipboard.writeText(text).then(function () {
          self.copied = true;
          setTimeout(function () { self.copied = false; }, 1500);
        });
      }
    };
  });

});

/* ── Global helpers (not Alpine) ──────────────────────────────── */

/* Scroll-to-top button */
(function () {
  var btn = document.getElementById('scroll-top-btn');
  if (!btn) return;
  function update() { btn.classList.toggle('visible', window.scrollY > 300); }
  window.addEventListener('scroll', update, { passive: true });
  update();
})();

/* GET button sparkle burst */
(function () {
  if (window.matchMedia && window.matchMedia('(prefers-reduced-motion: reduce)').matches) return;
  document.addEventListener('click', function (e) {
    var btn = e.target && e.target.closest
      ? e.target.closest('.get-burst-trigger,.pill-get,.featured-cta')
      : null;
    if (!btn || btn.disabled) return;
    btn.classList.remove('get-popping');
    void btn.offsetWidth;
    btn.classList.add('get-popping');
    setTimeout(function () { btn.classList.remove('get-popping'); }, 460);
    var r = btn.getBoundingClientRect();
    var cx = r.left + r.width / 2, cy = r.top + r.height / 2;
    var ring = document.createElement('span');
    ring.className = 'get-ring';
    ring.style.cssText = 'left:' + cx + 'px;top:' + cy + 'px;width:' + Math.max(r.width, 52) + 'px;height:' + Math.max(r.height, 34) + 'px';
    document.body.appendChild(ring);
    setTimeout(function () { ring.remove(); }, 560);
    for (var i = 0; i < 10; i++) {
      var sp = document.createElement('span');
      var ang = (Math.PI * 2 * i / 10) + (Math.random() * 0.25 - 0.125);
      var dist = 34 + Math.random() * 28;
      sp.className = 'get-spark' + (i % 3 === 0 ? ' alt' : '');
      sp.style.cssText = 'left:' + cx + 'px;top:' + cy + 'px';
      sp.style.setProperty('--dx', (Math.cos(ang) * dist).toFixed(1) + 'px');
      sp.style.setProperty('--dy', (Math.sin(ang) * dist - 6).toFixed(1) + 'px');
      sp.style.setProperty('--s', (0.75 + Math.random() * 0.65).toFixed(2));
      document.body.appendChild(sp);
      (function (el) { setTimeout(function () { el.remove(); }, 620); })(sp);
    }
  }, true);
})();
