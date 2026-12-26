/*
 * Reference program for the Go port, see README.md.
 *
 * driver <kbit/s>        encodes s16le stereo at 48 kHz from standard input to standard output.
 * driver <kbit/s> model  writes the spectrum and hearing model results before quantization.
 * driver tables          writes the calculated tables of all bitrates.
 */
#include <config.h>

#include <math.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#include "lame.h"
#include "machine.h"
#include "encoder.h"
#include "util.h"
#include "lame_global_flags.h"
#include "quantize.h"
#include "quantize_pvt.h"

#define PUT(v) fwrite(&(v), sizeof(v), 1, stdout)
#define PUT_N(p, n) fwrite((p), sizeof *(p), (n), stdout)

static int model;

/* The powf of a C library can miss the nearest value in the last bit. The port rounds the
 * double result, so the model is compared with a powf that does the same. */
#define powf(x, y) (model ? (float) pow((x), (y)) : (powf)((x), (y)))
#include "psymodel.c"
#undef powf

/* Write the model's results, local to lame_encode_mp3_frame, just before the quantizer runs. */
#define CBR_iteration_loop(...) do { \
    if (model) { \
        PUT(gfc->sv_qnt.masking_lower); \
        for (int j = 0; j < 2; j++) { \
            PUT(gfc->l3_side.tt[j][0].granule.block_type); \
            PUT(masking_LR[j]); PUT(masking_MS[j]); PUT(ms_ener_ratio[j]); \
            PUT(pe[j]); PUT(pe_MS[j]); PUT(gfc->ov_psy.loudness_sq[j]); \
            PUT(gfc->l3_side.tt[j][0].granule.xr); PUT(gfc->l3_side.tt[j][1].granule.xr); \
        } \
        PUT(gfc->ATH->adjust_factor); PUT(gfc->ov_enc.mode_ext); \
    } \
    (CBR_iteration_loop)(__VA_ARGS__); \
} while (0)
#include "encoder.c"

static void
check(int failed)
{
    if (failed) {
        fputs("driver: LAME reports an error\n", stderr);
        exit(1);
    }
}

static lame_t
open_encoder(int kbit)
{
    lame_t  p = lame_init();
    check(!p);
    lame_set_in_samplerate(p, 48000);
    lame_set_out_samplerate(p, 48000);
    lame_set_mode(p, JOINT_STEREO);
    lame_set_brate(p, kbit);
    lame_set_bWriteVbrTag(p, 0);
    check(lame_set_vector_routines(p, "none") || lame_init_params(p));
    return p;
}

static void
put_mp3(unsigned char const *mp3, int size)
{
    check(size < 0);
    if (!model)
        PUT_N(mp3, size);
}

static void
put_bands(PsyConst_CB2SB_t const *b)
{
    for (int i = 0; i < b->n_sb; i++) {
        PUT(b->bo[i]);
        PUT(b->bo_weight[i]);
    }
}

static void
put_partitions(PsyConst_CB2SB_t const *b, FLOAT const *ath)
{
    int     n = 0;
    for (int i = 0; i < b->npart; i++) {
        PUT(b->numlines[i]);
        PUT(b->s3ind[i]);
        PUT(b->mld_cb[i]);
        PUT(b->masking_lower[i]);
        PUT(b->minval[i]);
        PUT(ath[i]);
        n += b->s3ind[i][1] - b->s3ind[i][0] + 1;
    }
    PUT_N(b->s3, n);
    put_bands(b);
}

static void
put_tables(int kbit)
{
    lame_t  p = open_encoder(kbit);
    lame_internal_flags const *g = p->internal_flags;
    put_partitions(&g->cd_psy->l, g->ATH->cb_l);
    put_bands(&g->cd_psy->l_to_s);
    put_partitions(&g->cd_psy->s, g->ATH->cb_s);
    PUT(g->ATH->eql_w);
    PUT(g->cfg.ATH_offset_factor);
    PUT(g->ATH->floor);
    PUT_N(g->ATH->l, 21);
    PUT_N(g->ATH->s, 12);
    PUT(g->cd_psy->window);
    PUT(g->cd_psy->window_s);
    PUT(ipow20);
    PUT(pow20);
    PUT(pow43);
    for (int k = 0; k <= IXMAX_VAL; k++) {
        /* The smallest y that quantize_lines_xrpow turns into k + 1. Search up from just below. */
        float   y = k + .9999f * (1 - adj43[k]);
        while ((int) (float) (y + adj43[k]) == k)
            y = nextafterf(y, k + 1);
        PUT(y);
    }
    lame_close(p);
}

int
main(int argc, char **argv)
{
    short   pcm[2 * 1152];
    unsigned char mp3[12000];
    int     n;
    lame_t  p;

    if (argc < 2)
        return 2;
    model = argc > 2;
    if (!strcmp(argv[1], "tables")) {
        for (int i = 5; i <= 14; i++)
            put_tables(lame_get_bitrate(1, i));
        return 0;
    }
    p = open_encoder(atoi(argv[1]));
    while ((n = fread(pcm, 4, 1152, stdin)) > 0)
        put_mp3(mp3, lame_encode_buffer_interleaved(p, pcm, n, mp3, sizeof mp3));
    put_mp3(mp3, lame_encode_flush(p, mp3, sizeof mp3));
    lame_close(p);
    return 0;
}
