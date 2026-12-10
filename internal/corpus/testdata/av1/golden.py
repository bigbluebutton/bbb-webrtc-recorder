"""Writes a .want file: the AV1 header fields of an IVF, one line per OBU,
from what ffmpeg's trace_headers bitstream filter prints. The fields
trace_headers does not print are the values the AV1 specification infers.
The test reads the same fields with the corpus reader and compares the lines.

    ffmpeg -hide_banner -loglevel trace -i <name>.ivf -c copy \
        -bsf:v trace_headers -f null - 2>&1 | grep '^\[trace_headers' > trace.txt
    python3 -I golden.py < trace.txt > <name>.want

The .want files in this directory come from ffmpeg 6.1.1.
"""
import re
import sys

LINE = re.compile(r'^\[trace_headers @ [^\]]*\] (.*)$')
ELEM = re.compile(r'^(\d+)\s+(\S+)\s+([01]*)\s*= (-?\d+)$')
NAMES = {1: 'SEQ', 2: 'TD', 3: 'FH', 4: 'TG', 5: 'META', 6: 'FRAME', 7: 'RFH', 8: 'TL', 15: 'PAD'}
FH_READ = re.compile(r'^(show_existing_frame|frame_to_show_map_idx|frame_presentation_time|display_frame_id|'
                     r'frame_type|show_frame|showable_frame|error_resilient_mode|disable_cdf_update|'
                     r'allow_screen_content_tools|force_integer_mv|current_frame_id|frame_size_override_flag|'
                     r'order_hint|primary_ref_frame|buffer_removal_time_present_flag|buffer_removal_time\[\d+\]|'
                     r'refresh_frame_flags|ref_order_hint\[\d+\]|frame_width_minus_1|frame_height_minus_1|'
                     r'use_superres|coded_denom|render_and_frame_size_different|render_width_minus_1|'
                     r'render_height_minus_1|allow_intrabc|frame_refs_short_signaling|last_frame_idx|'
                     r'gold_frame_idx|ref_frame_idx\[\d+\]|delta_frame_id_minus1\[\d+\]|found_ref\[\d+\])$')


def sections(lines):
    """Yields (unit, [(kind, elems)]) per packet; kind is 'OBU header',
    'Sequence Header', 'Frame Header', ..."""
    unit, cur = -1, None
    for raw in lines:
        m = LINE.match(raw.rstrip('\n'))
        if not m:
            continue
        s = m.group(1)
        if s.startswith('Packet:'):
            unit += 1
            continue
        if unit < 0:
            continue  # extradata
        e = ELEM.match(s)
        if e:
            cur[1].append((int(e.group(1)), e.group(2), e.group(3), int(e.group(4))))
        else:
            cur = (s, [])
            yield unit, cur


def main():
    seq = None
    out = []
    obus = []  # (unit, header elems, [body sections])
    for unit, sec in sections(sys.stdin):
        if sec[0] == 'OBU header':
            obus.append((unit, sec[1], []))
        else:
            obus[-1][2].append(sec)
    # A temporal unit starts at its temporal delimiter (AV1 7.5); ffmpeg's
    # packets may hold more than one.
    unit, i = -1, 0
    for _, hdr, body in obus:
        h = {n: v for _, n, _, v in hdr}
        t = h['obu_type']
        if t == 2:
            unit, i = unit + 1, 0
        else:
            i += 1
        line = 'unit %d obu %d %s' % (unit, i, NAMES.get(t, 'T%d' % t))
        if h['obu_extension_flag']:
            line += ' tid=%d sid=%d' % (h['temporal_id'], h['spatial_id'])
        last = hdr[-1]
        base = last[0] + len(last[2])
        elems = [e for _, es in body for e in es]
        f = {n: v for _, n, _, v in elems}
        if t == 1:
            seq = seq_fields(f)
            trail = [p for p, n, _, _ in elems if n == 'trailing_one_bit']
            line += ' ' + seq['text'] + ' bits=%d' % (trail[0] - base)
        elif t in (3, 6, 7):
            line += ' ' + frame_fields(f, elems, seq, base)
        out.append(line)
    print('\n'.join(out))


def seq_fields(f):
    g = lambda n, d=0: f.get(n, d)
    p = g('seq_profile')
    reduced = g('reduced_still_picture_header')
    ops = []
    for i in range(g('operating_points_cnt_minus_1') + 1):
        ops.append('%d:%d:%d:%d:%d' % (g('operating_point_idc[%d]' % i), g('seq_level_idx[%d]' % i),
                                       g('seq_tier[%d]' % i), g('decoder_model_present_for_this_op[%d]' % i),
                                       g('initial_display_delay_minus_1[%d]' % i, -1) + 1))
    order = g('order_hint_bits_minus_1') + 1 if g('enable_order_hint') else 0
    if reduced:
        sct = imv = 2
    else:
        sct = 2 if g('seq_choose_screen_content_tools') else g('seq_force_screen_content_tools')
        imv = (2 if g('seq_choose_integer_mv') else g('seq_force_integer_mv')) if sct > 0 else 2
    high = g('high_bitdepth')
    depth = (12 if g('twelve_bit') else 10) if p == 2 and high else (10 if high else 8)
    mono = 0 if p == 1 else g('mono_chrome')
    cp, tc, mc = g('color_primaries', 2), g('transfer_characteristics', 2), g('matrix_coefficients', 2)
    csp, sepuv = 0, 0
    if mono:
        rng, sx, sy = g('color_range'), 1, 1
    elif (cp, tc, mc) == (1, 13, 0):
        rng, sx, sy = 1, 0, 0
        sepuv = g('separate_uv_delta_q')
    else:
        rng = g('color_range')
        if p == 0:
            sx, sy = 1, 1
        elif p == 1:
            sx, sy = 0, 0
        elif depth == 12:
            sx = g('subsampling_x')
            sy = g('subsampling_y') if sx else 0
        else:
            sx, sy = 1, 0
        if sx and sy:
            csp = g('chroma_sample_position')
        sepuv = g('separate_uv_delta_q')
    ids = '%d:%d' % (g('delta_frame_id_length_minus_2') + 2, g('additional_frame_id_length_minus_1') + 1) \
        if g('frame_id_numbers_present_flag') else '-'
    dm = '%d:%d:%d' % (g('buffer_delay_length_minus_1') + 1, g('buffer_removal_time_length_minus_1') + 1,
                       g('frame_presentation_time_length_minus_1') + 1) if g('decoder_model_info_present_flag') else '-'
    s = {
        'profile': p, 'still': g('still_picture'), 'reduced': reduced,
        'timing': g('timing_info_present_flag'), 'equal': g('equal_picture_interval'), 'model': dm,
        'ops': ','.join(ops), 'wbits': g('frame_width_bits_minus_1') + 1, 'hbits': g('frame_height_bits_minus_1') + 1,
        'max': '%dx%d' % (g('max_frame_width_minus_1') + 1, g('max_frame_height_minus_1') + 1),
        'ids': ids, 'sb128': g('use_128x128_superblock'), 'order': order, 'sct': sct, 'imv': imv,
        'superres': g('enable_superres'), 'depth': depth, 'mono': mono, 'sub': '%d,%d' % (sx, sy), 'csp': csp,
        'color': '%d/%d/%d' % (cp, tc, mc), 'range': rng, 'sepuv': sepuv, 'grain': g('film_grain_params_present'),
    }
    keys = ['profile', 'still', 'reduced', 'timing', 'equal', 'model', 'ops', 'wbits', 'hbits', 'max', 'ids',
            'sb128', 'order', 'sct', 'imv', 'superres', 'depth', 'mono', 'sub', 'csp', 'color', 'range', 'sepuv',
            'grain']
    s['text'] = ' '.join('%s=%s' % (k, s[k]) for k in keys)
    s['_reduced'] = reduced
    s['_max'] = (g('max_frame_width_minus_1') + 1, g('max_frame_height_minus_1') + 1)
    return s


def frame_fields(f, elems, seq, base):
    g = lambda n, d=0: f.get(n, d)
    end = base
    for p, n, bits, _ in elems:
        if not FH_READ.match(n):
            break
        if bits:
            end = p + len(bits)
    if seq['_reduced']:
        existing, ftype, show, showable, er = 0, 0, 1, 0, 1
    else:
        existing = g('show_existing_frame')
        if existing:
            return 'existing=%d bits=%d' % (g('frame_to_show_map_idx'), end - base)
        ftype, show = g('frame_type'), g('show_frame')
        showable = (1 if ftype != 0 else 0) if show else g('showable_frame')
        er = 1 if ftype == 3 or (ftype == 0 and show) else g('error_resilient_mode')
    override = 1 if ftype == 3 else (0 if seq['_reduced'] else g('frame_size_override_flag'))
    refresh = 255 if ftype == 3 or (ftype == 0 and show) else g('refresh_frame_flags')
    found = -1
    for i in range(7):
        if g('found_ref[%d]' % i) == 1:
            found = i
            break
    denom = g('coded_denom') + 9 if g('use_superres') else 8
    if found >= 0:
        size, coded, render = 'ref', 'ref', 'ref'
    else:
        if override:
            w, h = g('frame_width_minus_1') + 1, g('frame_height_minus_1') + 1
        else:
            w, h = seq['_max']
        coded = (w * 8 + denom // 2) // denom
        size = '%dx%d' % (w, h)
        if g('render_and_frame_size_different'):
            render = '%dx%d' % (g('render_width_minus_1') + 1, g('render_height_minus_1') + 1)
        else:
            render = size
    fid = g('current_frame_id') if 'current_frame_id' in f else '-'
    return ('type=%d show=%d showable=%d er=%d override=%d refresh=%d short=%d foundref=%d size=%s coded=%s '
            'denom=%d render=%s id=%s intrabc=%d bits=%d') % (
        ftype, show, showable, er, override, refresh, g('frame_refs_short_signaling'), found, size, coded, denom,
        render, fid, g('allow_intrabc'), end - base)


main()
