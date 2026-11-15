--
-- PostgreSQL database dump
--



SET statement_timeout = 0;
SET lock_timeout = 0;
SET idle_in_transaction_session_timeout = 0;
SET transaction_timeout = 0;
SET client_encoding = 'UTF8';
SET standard_conforming_strings = on;
SELECT pg_catalog.set_config('search_path', '', false);
SET check_function_bodies = false;
SET xmloption = content;
SET client_min_messages = warning;
SET row_security = off;

--
-- Name: entry_level; Type: TYPE; Schema: public; Owner: -
--

CREATE TYPE public.entry_level AS ENUM (
    'suggestion',
    'error'
);


--
-- Name: entry_status; Type: TYPE; Schema: public; Owner: -
--

CREATE TYPE public.entry_status AS ENUM (
    'pending',
    'accepted'
);


SET default_tablespace = '';

SET default_table_access_method = heap;

--
-- Name: entity; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.entity (
    uuid uuid NOT NULL,
    type text NOT NULL,
    language text NOT NULL,
    title text NOT NULL,
    names text[] NOT NULL,
    description text DEFAULT ''::text NOT NULL,
    usable boolean DEFAULT false NOT NULL,
    updated timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: entry; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.entry (
    language text NOT NULL,
    entry text NOT NULL,
    status public.entry_status DEFAULT 'pending'::public.entry_status NOT NULL,
    description text NOT NULL,
    common_mistakes text[],
    level public.entry_level DEFAULT 'error'::public.entry_level NOT NULL,
    data jsonb,
    updated timestamp with time zone DEFAULT now() NOT NULL,
    updated_by text DEFAULT ''::text NOT NULL
);


--
-- Name: eventlog; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.eventlog (
    id bigint NOT NULL,
    language text NOT NULL,
    entry text NOT NULL,
    deleted boolean DEFAULT false NOT NULL,
    created timestamp with time zone DEFAULT now() NOT NULL,
    kind text DEFAULT 'entry'::text NOT NULL
);


--
-- Name: eventlog_id_seq; Type: SEQUENCE; Schema: public; Owner: -
--

ALTER TABLE public.eventlog ALTER COLUMN id ADD GENERATED ALWAYS AS IDENTITY (
    SEQUENCE NAME public.eventlog_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1
);


--
-- Name: job_lock; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.job_lock (
    name text NOT NULL,
    holder text NOT NULL,
    touched timestamp with time zone NOT NULL,
    iteration bigint NOT NULL
);


--
-- Name: rule; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.rule (
    id bigint NOT NULL,
    language text NOT NULL,
    name text NOT NULL,
    status public.entry_status DEFAULT 'pending'::public.entry_status NOT NULL,
    description text NOT NULL,
    level public.entry_level DEFAULT 'error'::public.entry_level NOT NULL,
    pattern text NOT NULL,
    replacement text NOT NULL,
    data jsonb,
    updated timestamp with time zone DEFAULT now() NOT NULL,
    updated_by text DEFAULT ''::text NOT NULL
);


--
-- Name: rule_id_seq; Type: SEQUENCE; Schema: public; Owner: -
--

ALTER TABLE public.rule ALTER COLUMN id ADD GENERATED ALWAYS AS IDENTITY (
    SEQUENCE NAME public.rule_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1
);


--
-- Name: schema_version; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.schema_version (
    version integer NOT NULL
);


--
-- Name: sync_state; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.sync_state (
    name text NOT NULL,
    data jsonb NOT NULL,
    updated timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: entity entity_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.entity
    ADD CONSTRAINT entity_pkey PRIMARY KEY (uuid);


--
-- Name: entry entry_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.entry
    ADD CONSTRAINT entry_pkey PRIMARY KEY (language, entry);


--
-- Name: eventlog eventlog_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.eventlog
    ADD CONSTRAINT eventlog_pkey PRIMARY KEY (id);


--
-- Name: job_lock job_lock_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.job_lock
    ADD CONSTRAINT job_lock_pkey PRIMARY KEY (name);


--
-- Name: rule rule_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.rule
    ADD CONSTRAINT rule_pkey PRIMARY KEY (id);


--
-- Name: schema_version schema_version_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.schema_version
    ADD CONSTRAINT schema_version_pkey PRIMARY KEY (version);


--
-- Name: sync_state sync_state_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.sync_state
    ADD CONSTRAINT sync_state_pkey PRIMARY KEY (name);


--
-- Name: idx_entity_language; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_entity_language ON public.entity USING btree (language);


--
-- Name: idx_entry_pattern_ops; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_entry_pattern_ops ON public.entry USING btree (entry varchar_pattern_ops);


--
-- Name: idx_rule_language; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_rule_language ON public.rule USING btree (language);


--
-- PostgreSQL database dump complete
--


